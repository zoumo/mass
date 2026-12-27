//go:build darwin || linux

package sharedmassd

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"os"

	"golang.org/x/sys/unix"
)

type Daemon struct {
	Settings
	paths layout
	lock  *os.File
	token string
}

func Adopt(expected string) (_ *Daemon, result error) {
	paths, err := userLayout()
	if err != nil {
		return nil, err
	}
	if err := paths.check(); err != nil {
		return nil, err
	}
	lock := os.NewFile(inheritedLockFD, paths.lock)
	defer func() {
		if result != nil {
			_ = lock.Close()
		}
	}()
	info, err := lock.Stat()
	if err != nil {
		return nil, errors.New("shared massd did not inherit its owner lock")
	}
	current, err := privateInfo(paths.lock, 0o600)
	if err != nil || !os.SameFile(info, current) {
		return nil, errors.New("shared massd inherited the wrong owner lock")
	}
	unix.CloseOnExec(inheritedLockFD)
	if owned, err := tryLock(lock); err != nil || !owned {
		return nil, errors.New("shared massd does not own its inherited lock")
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	version, err := binaryVersion(self)
	if err != nil {
		return nil, err
	}
	if version != expected {
		return nil, errors.New("shared massd executable changed during startup")
	}
	if err := paths.prepareData(); err != nil {
		return nil, err
	}
	if err := paths.prepareToken(); err != nil {
		return nil, err
	}
	token, err := paths.readToken()
	if err != nil {
		return nil, err
	}
	settings := Settings{Socket: paths.socket, DataRoot: paths.data, TokenFile: paths.token, Version: version}
	return &Daemon{Settings: settings, paths: paths, lock: lock, token: token}, nil
}

func (d *Daemon) Close() error { return d.lock.Close() }

func (d *Daemon) Publish(next http.Handler, ready func() bool, stop context.CancelFunc) (http.Handler, error) {
	socket, err := privateInfo(d.paths.socket, os.ModeSocket|0o600)
	if err != nil {
		return nil, err
	}
	data, err := d.paths.dataIdentity()
	if err != nil {
		return nil, err
	}
	receipt := receipt{
		Instance: randomHex(), Version: d.Version, DataRoot: d.DataRoot, Data: data,
		Socket: identity(socket), ChangedNS: changeTimeNS(stat(socket)),
	}
	encoded, err := json.Marshal(receipt)
	if err != nil {
		return nil, err
	}
	if _, err := privateInfo(d.paths.receipt, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := writePrivate(d.paths.receipt, encoded); err != nil {
		return nil, err
	}
	return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path != instancePath {
			next.ServeHTTP(response, request)
			return
		}
		response.Header().Set("Cache-Control", "no-store")
		response.Header().Set("Connection", "close")
		auth := request.Header.Values("Authorization")
		if len(auth) != 1 || subtle.ConstantTimeCompare([]byte(auth[0]), []byte("Bearer "+d.token)) != 1 ||
			len(request.Header.Values("Origin")) != 0 || request.Body != http.NoBody {
			response.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch request.Method {
		case http.MethodGet:
			if !ready() {
				response.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			response.Header().Set("Content-Type", "application/json")
			_, _ = response.Write(encoded)
		case http.MethodPost:
			if request.Header.Get(instanceHeader) != receipt.Instance {
				response.WriteHeader(http.StatusConflict)
				return
			}
			response.WriteHeader(http.StatusAccepted)
			stop()
		default:
			response.WriteHeader(http.StatusMethodNotAllowed)
		}
	}), nil
}
