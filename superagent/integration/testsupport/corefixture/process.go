package corefixture

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/triggeridentity"
)

// Keep race instrumentation on while letting Core test processes exit promptly.
func RaceEnv() string {
	return "GORACE=" + strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0")
}

func Command(ctx context.Context, executable string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Env = append(cmd.Environ(), RaceEnv())
	return cmd
}

type Process struct {
	Cmd           *exec.Cmd
	Endpoint      string
	MASSDEndpoint string
	Stderr        bytes.Buffer
	Done          chan error
	Stopped       bool
}

type Fixture struct {
	t                        *testing.T
	Dir, Config, Data, Token string
	Executable               string
}

func New(t *testing.T) *Fixture {
	t.Helper()
	dir := t.TempDir()
	f := &Fixture{t: t, Dir: dir, Config: filepath.Join(dir, "config.yaml"), Data: filepath.Join(dir, "data"), Token: strings.Repeat("a", 48)}
	f.Configure(0)
	return f
}

const FixtureStableMCP = "externalURL: http://127.0.0.1:24370\n"

func (f *Fixture) Configure(pages int) {
	f.t.Helper()
	WriteFile(f.t, f.Config, fmt.Sprintf("dataDir: %s\nlisten: 127.0.0.1:0\nstorageMaxPages: %d\n", f.Data, pages)+FixtureStableMCP)
}

func (f *Fixture) SeedToken(name, token string) string {
	f.t.Helper()
	dir := filepath.Join(f.Data, "credentials")
	require.NoError(f.t, os.MkdirAll(dir, 0o700))
	path := filepath.Join(dir, name)
	WriteFile(f.t, path, token)
	return path
}

func WriteFile(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *Fixture) coreExecutable() string {
	if f.Executable != "" {
		return f.Executable
	}
	return BuildCoreWithGates(f.t)
}

func (f *Fixture) Start(env ...string) *Process {
	f.t.Helper()
	if _, err := os.Stat(filepath.Join(f.Data, "credentials", "triggers.token")); errors.Is(err, os.ErrNotExist) {
		f.SeedToken("triggers.token", f.Token)
	} else {
		require.NoError(f.t, err)
	}
	return f.StartConfigured(env...)
}

func (f *Fixture) StartConfigured(env ...string) *Process {
	f.t.Helper()
	return f.StartCommand("serve", f.Config, env...)
}

func (f *Fixture) StartCommand(command, config string, env ...string) *Process {
	f.t.Helper()
	p := &Process{Done: make(chan error, 1)}
	p.Cmd = exec.CommandContext(context.Background(), f.coreExecutable(), command, "--config", config)
	if os.Getenv("SUPERAGENT_BROWSER_TEST") == "1" || os.Getenv("SUPERAGENT_ROUTING_BROWSER_TEST") == "1" {
		// Playwright signals the fixture's group. The Go fixture stops its own Core.
		p.Cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	home := filepath.Join(f.Dir, "empty-home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		f.t.Fatal(err)
	}
	p.Cmd.Env = append([]string{"HOME=" + home, "PATH=" + home}, env...)
	p.Cmd.Env = append(p.Cmd.Env, RaceEnv())
	p.Cmd.Stderr = &p.Stderr
	stdout, err := p.Cmd.StdoutPipe()
	if err != nil {
		f.t.Fatal(err)
	}
	if err = p.Cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	go func() { p.Done <- p.Cmd.Wait() }()
	f.t.Cleanup(func() {
		p.Stop(f.t, p.Endpoint == "")
	})
	line := make(chan []byte, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		if scanner.Scan() {
			line <- append([]byte(nil), scanner.Bytes()...)
		} else {
			line <- nil
		}
	}()
	select {
	case b := <-line:
		var info struct {
			Endpoint      string `json:"endpoint"`
			MassdEndpoint string `json:"massdEndpoint"`
		}
		if json.Unmarshal(b, &info) != nil || info.Endpoint == "" {
			waitErr := p.abortStartup(f.t)
			f.t.Fatalf("startup failed: %v %s %s", waitErr, b, p.Stderr.String())
		}
		p.Endpoint = info.Endpoint
		p.MASSDEndpoint = info.MassdEndpoint
	case <-time.After(20 * time.Second):
		waitErr := p.abortStartup(f.t)
		f.t.Fatalf("startup timeout: %v %s", waitErr, p.Stderr.String())
	}
	return p
}

func (p *Process) abortStartup(t *testing.T) error {
	t.Helper()
	killErr := p.Cmd.Process.Kill()
	if killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
		t.Errorf("kill Core after startup failure: %v", killErr)
	}
	waitErr := <-p.Done
	p.Stopped = true
	t.Logf("Core process released after startup failure pid=%d", p.Cmd.Process.Pid)
	return waitErr
}

func (p *Process) Stop(t *testing.T, kill bool) {
	t.Helper()
	if p.Stopped {
		return
	}
	var err error
	if kill {
		err = p.Cmd.Process.Kill()
	} else {
		err = p.Cmd.Process.Signal(syscall.SIGTERM)
	}
	if err != nil && (!kill || !errors.Is(err, os.ErrProcessDone)) {
		t.Errorf("signal Core: %v", err)
	}
	p.WaitStopped(t, kill)
}

func (p *Process) WaitStopped(t *testing.T, kill bool) {
	t.Helper()
	select {
	case err := <-p.Done:
		if !kill && err != nil {
			t.Errorf("shutdown: %v %s", err, p.Stderr.String())
		}
	case <-time.After(15 * time.Second):
		_ = p.Cmd.Process.Kill()
		<-p.Done //nolint:errcheck // The forced-kill exit result is not actionable.
		t.Error("Core process failed to exit before the deadline")
	}
	p.Stopped = true
	if p.Endpoint == "" {
		return
	}
	client := http.Client{Timeout: 300 * time.Millisecond, Transport: &http.Transport{}}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, p.Endpoint+"/status", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := client.Do(req); err == nil {
		_ = r.Body.Close()
		t.Fatal("listener still reachable after exit")
	}
	t.Logf("process released pid=%d forced=%t endpoint=%s", p.Cmd.Process.Pid, kill, p.Endpoint)
}

const fixtureConversation = "conversation:Case/%原文"

func FixtureThreadID(conversation string) string {
	return "dws:" + strings.ReplaceAll(url.PathEscape(conversation), ":", "%3A")
}

func SetTriggerConversation(req *model.SubmitTriggerMessageRequest, conversation string) {
	req.Message.ThreadID = FixtureThreadID(conversation)
	req.ReplyTarget = json.RawMessage(fmt.Sprintf(`{"type":"dws","conversationId":%q,"messageId":%q,"actorId":"sender-1"}`, conversation, req.Message.SourceMessageID))
}

func TriggerInput(id string) model.SubmitTriggerMessageRequest {
	req := model.SubmitTriggerMessageRequest{OperationID: "op-" + id, Message: model.TriggerMessage{
		RoutingPolicy: "direct", SourceMessageID: id, Content: []events.ContentBlock{events.Text("Original input " + id)},
	}}
	SetTriggerConversation(&req, fixtureConversation)
	return req
}

var TriggerSource = delivery.Source{Source: "dws", AccountID: "account-1"}

func SetTriggerHeaders(req *http.Request, source delivery.Source) {
	if source.Source != "" {
		req.Header.Set(triggeridentity.SourceHeader, source.Source)
	}
	if source.AccountID != "" {
		req.Header.Set(triggeridentity.AccountHeader, source.AccountID)
	}
}

func Request(t *testing.T, method, endpoint, path, token string, body any, sources ...delivery.Source) (int, []byte) {
	t.Helper()
	var b []byte
	if body != nil {
		var err error
		b, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	req, err := http.NewRequestWithContext(context.Background(), method, endpoint+path, bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if len(sources) != 0 {
		SetTriggerHeaders(req, sources[0])
	} else if token != "" && (req.URL.Path == "/apis/core/v1/trigger-messages" || strings.HasPrefix(req.URL.Path, ChannelOutboxPath)) {
		SetTriggerHeaders(req, TriggerSource)
	}
	c := http.Client{Timeout: 10 * time.Second}
	r, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Body.Close() }()
	b, err = io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	return r.StatusCode, b
}

func SubmitTriggerInput(t *testing.T, p *Process, f *Fixture, r model.SubmitTriggerMessageRequest) model.Receipt {
	t.Helper()
	status, b := Request(t, "POST", p.Endpoint, "/apis/core/v1/trigger-messages", f.Token, r)
	if status != 200 {
		t.Fatalf("submit %d: %s", status, b)
	}
	var receipt model.Receipt
	if err := json.Unmarshal(b, &receipt); err != nil {
		t.Fatal(err)
	}
	return receipt
}

func Page(t *testing.T, p *Process, kind string) model.Page {
	t.Helper()
	status, b := Request(t, "GET", p.Endpoint, "/apis/core/v1/"+kind, "", nil)
	if status != 200 {
		t.Fatalf("query %d %s", status, b)
	}
	var result model.Page
	if err := json.Unmarshal(b, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func (f *Fixture) Fails(code string) {
	f.t.Helper()
	cmd := exec.CommandContext(context.Background(), BuildCoreWithGates(f.t), "serve", "--config", f.Config)
	cmd.Env = []string{"HOME=" + f.Dir, "PATH=" + f.Dir, RaceEnv()}
	out, err := cmd.CombinedOutput()
	if err == nil || !bytes.Contains(out, []byte(code)) {
		f.t.Fatalf("expected startup %s: %v %s", code, err, out)
	}
	f.t.Logf("startup refused with %s", code)
}
