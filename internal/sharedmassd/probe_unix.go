//go:build darwin || linux

package sharedmassd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/zoumo/mass/massd/pkg/client"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/transport/unixsocket"
)

const (
	endpoint       = "ws://localhost" + rpcwire.WebSocketPath
	instancePath   = "/__massd/shared-instance"
	instanceHeader = "Massd-Instance"
	probeTimeout   = 3 * time.Second
)

var errNotListening = errors.New("shared massd is not listening")

type receipt struct {
	Instance  string `json:"instance"`
	Version   string `json:"version"`
	DataRoot  string `json:"dataRoot"`
	Data      fileID `json:"data"`
	Socket    fileID `json:"socket"`
	ChangedNS int64  `json:"socketChangedNs,omitempty"`
	Anchored  bool   `json:"socketAnchored,omitempty"`
}

func (r receipt) ownsSocket(info os.FileInfo) bool {
	return r.Socket == identity(info)
}

func (paths layout) readRecord() (receipt, error) {
	var value receipt
	raw, err := readPrivate(paths.receipt, 4096)
	if err != nil {
		return value, err
	}
	if rpcwire.DecodeStrict(raw, &value) != nil || !validHex(value.Instance, 64) {
		return value, errors.New("invalid shared massd instance record")
	}
	return value, nil
}

func (paths layout) checkRecordData(value receipt) error {
	data, err := paths.dataIdentity()
	if err != nil {
		return err
	}
	if value.DataRoot != paths.data || data != value.Data {
		return fmt.Errorf("shared massd data root identity does not match %s", paths.data)
	}
	return nil
}

func (paths layout) readReceipt(version string, socket os.FileInfo) (receipt, error) {
	value, err := paths.readRecord()
	if err != nil {
		return value, err
	}
	if err := paths.checkSocketOwnership(value, socket); err != nil {
		return value, err
	}
	if err := paths.checkRecordData(value); err != nil {
		return value, err
	}
	if value.Version != version {
		return value, errors.New("shared massd executable version conflict; stop the matching instance before changing versions")
	}
	return value, nil
}

func (paths layout) probe(ctx context.Context, version string) (receipt, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	var actual receipt
	socket, err := paths.readSocket(ctx)
	if errors.Is(err, os.ErrNotExist) {
		return actual, errNotListening
	}
	if err != nil {
		return actual, err
	}
	token, err := paths.readToken()
	if err != nil {
		return actual, err
	}
	raw, err := paths.request(ctx, http.MethodGet, token, "", http.StatusOK)
	if err != nil {
		var opErr *net.OpError
		var pathErr *os.PathError
		if (errors.As(err, &opErr) && opErr.Op == "dial" && (errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOENT))) ||
			(errors.As(err, &pathErr) && pathErr.Path == paths.socket && errors.Is(err, os.ErrNotExist)) {
			return actual, errNotListening
		}
		return actual, fmt.Errorf("shared massd identity probe: %w", err)
	}
	expected, err := paths.readReceipt(version, socket)
	if err != nil {
		return actual, err
	}
	if rpcwire.DecodeStrict(raw, &actual) != nil || actual != expected {
		return actual, errors.New("shared massd live identity does not match its instance record")
	}
	rpc, err := client.New(endpoint, token, client.Options{
		SocketPath: paths.socket, WriteTimeout: probeTimeout, SubscriptionQueueCapacity: 1,
	})
	if err != nil {
		return actual, err
	}
	defer rpc.Close()
	var initialized rpcwire.Initialized
	if err := rpc.Initialize(ctx, nil, &initialized); err != nil {
		return actual, fmt.Errorf("shared massd WebSocket initialization failed: %w", err)
	}
	if initialized.ServerInfo.Name != rpcwire.ServerName || initialized.ServerInfo.Version != expected.Version {
		return actual, errors.New("shared massd WebSocket server identity/version mismatch")
	}
	current, err := privateInfo(paths.socket, os.ModeSocket|0o600)
	if err != nil {
		return actual, err
	}
	if !os.SameFile(socket, current) || !expected.ownsSocket(current) {
		return actual, errors.New("shared massd socket changed during initialization")
	}
	after, err := paths.readReceipt(version, current)
	if err != nil {
		return actual, err
	}
	if after != actual {
		return actual, errors.New("shared massd instance changed during initialization")
	}
	return actual, nil
}

func (paths layout) readSocket(ctx context.Context) (os.FileInfo, error) {
	socket, err := os.Lstat(paths.socket)
	if err != nil {
		return nil, err
	}
	if socket.Mode().Type() == os.ModeSocket && stat(socket).Uid == uint32(os.Geteuid()) && socket.Mode().Perm() != 0o600 {
		delay := time.NewTimer(25 * time.Millisecond)
		defer delay.Stop()
		select {
		case <-delay.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return privateInfo(paths.socket, os.ModeSocket|0o600)
}

func (paths layout) request(ctx context.Context, method, token, instance string, status int) ([]byte, error) {
	wire := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return unixsocket.DialContext(ctx, paths.socket)
		},
		DisableKeepAlives: true,
	}
	httpClient := &http.Client{
		Transport:     wire,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}
	request, err := http.NewRequestWithContext(ctx, method, "http://localhost"+instancePath, http.NoBody)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	if instance != "" {
		request.Header.Set(instanceHeader, instance)
	}
	response, err := httpClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != status {
		return nil, fmt.Errorf("unexpected HTTP status %d", response.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, 4097))
	if len(raw) > 4096 {
		return nil, errors.New("oversized shared massd identity response")
	}
	return raw, err
}

func Stop(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	paths, err := userLayout()
	if err != nil {
		return err
	}
	if err := paths.check(); err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	version, err := binaryVersion(self)
	if err != nil {
		return err
	}
	lock, err := openPrivate(paths.lock, unix.O_RDWR)
	if err != nil {
		return err
	}
	defer lock.Close()
	if owned, err := tryLock(lock); err != nil || owned {
		return errors.New("no running shared massd owner to stop")
	}
	actual, err := paths.probe(ctx, version)
	if err != nil {
		return err
	}
	token, err := paths.readToken()
	if err != nil {
		return err
	}
	if _, err := paths.request(ctx, http.MethodPost, token, actual.Instance, http.StatusAccepted); err != nil {
		return err
	}
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		owned, err := tryLock(lock)
		if err != nil {
			return err
		}
		if owned {
			if _, err := os.Lstat(paths.socket); errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return errors.New("shared massd owner released its lock but the socket remains")
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("shared massd shutdown not confirmed: %w", ctx.Err())
		case <-tick.C:
		}
	}
}
