// Command testpeer is MASS's test-only strict protocol peer. It replays an
// explicit authored scenario and never launches a real agent or tool.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	nativeclaude "github.com/zoumo/agent-sdk-go/client/claude"

	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer/replay"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer/scenario"
)

const (
	exitOK            = 0
	exitFailure       = 1
	exitConfiguration = 2
	exitCanceled      = 3
	exitDisconnect    = 4
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	var native []string
	for i, arg := range args {
		if arg == "--" {
			native = args[i+1:]
			args = args[:i]
			break
		}
	}
	if slices.Contains(native, "--version") {
		fmt.Fprintln(os.Stdout, nativeclaude.MinimumCLIVersion+" (Claude Code)")
		return exitOK
	}
	assignedSessionID := ""
	claimSession := false
	resumeSession := false
	for _, arg := range native {
		if value, ok := strings.CutPrefix(arg, "--session-id="); ok {
			assignedSessionID = value
		}
		if arg == "--await-claim" {
			claimSession = true
		}
		if value, ok := strings.CutPrefix(arg, "--resume="); ok {
			assignedSessionID = value
			resumeSession = true
		}
	}
	if claimSession {
		// The synthetic CLI assigns the identity a real spare would obtain from
		// claim_session; scripted session_id and cwd placeholders follow that
		// binding.
		assignedSessionID = uuid.NewString()
	}

	fs := flag.NewFlagSet("mass-testpeer", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	provider := fs.String("provider", "", "native protocol adapter: codex or claude")
	source := fs.String("scenario", "", "explicit authored scenario file")
	receipt := fs.String("receipt", "", "new success receipt file")
	if err := fs.Parse(args); err != nil {
		return exitConfiguration
	}
	limits, err := scenario.DefaultLimits(*provider)
	if err != nil || *source == "" {
		fmt.Fprintln(os.Stderr, "mass-testpeer: provider codex|claude and --scenario FILE are required")
		return exitConfiguration
	}
	document, err := readScenario(*source, *provider, limits)
	if err != nil {
		fmt.Fprintln(os.Stderr, "mass-testpeer:", err)
		return exitConfiguration
	}
	if *provider == "claude" && expectsStartupSettings(document) {
		if err := testpeer.ValidateClaudePermissionArgs(native, testpeer.ClaudeFullAccessMode, testpeer.ClaudeFullAccessSandbox); err != nil {
			fmt.Fprintln(os.Stderr, "mass-testpeer:", err)
			return exitConfiguration
		}
	}
	if *receipt != "" {
		if _, err = os.Lstat(*receipt); err == nil {
			fmt.Fprintln(os.Stderr, "mass-testpeer: receipt already exists")
			return exitConfiguration
		} else if !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(os.Stderr, "mass-testpeer:", err)
			return exitConfiguration
		}
	}

	timeout := document.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
		if *provider == "claude" {
			timeout = 10 * time.Second
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	deadline := time.Now().Add(timeout)
	_ = os.Stdin.SetReadDeadline(deadline)
	_ = os.Stdout.SetWriteDeadline(deadline)

	var output io.Writer = os.Stdout
	if path := os.Getenv("MASS_TESTPEER_UNSUBSCRIBE_GATE"); path != "" && *provider == "codex" && document.Provenance == "synthetic" {
		output = &unsubscribeGate{Writer: output, ctx: ctx, path: path}
	}
	if claimSession || resumeSession {
		cwd, cwdErr := os.Getwd()
		if cwdErr != nil {
			fmt.Fprintln(os.Stderr, "mass-testpeer:", cwdErr)
			return exitConfiguration
		}
		if resumeSession {
			err = replay.RunResume(ctx, document, limits, os.Stdin, os.Stdout, assignedSessionID, cwd)
		} else {
			err = replay.RunClaim(ctx, document, limits, os.Stdin, os.Stdout, assignedSessionID, cwd)
		}
	} else {
		err = replay.Run(ctx, document, limits, os.Stdin, output, assignedSessionID)
	}
	if err == nil {
		if *receipt != "" {
			err = writeReceipt(ctx, *receipt, *provider, document)
		}
		if err == nil {
			return exitOK
		}
	}
	fmt.Fprintln(os.Stderr, "mass-testpeer:", err)
	switch {
	case errors.Is(err, replay.ErrDisconnected):
		return exitDisconnect
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled), errors.Is(err, os.ErrDeadlineExceeded):
		return exitCanceled
	default:
		return exitFailure
	}
}

type unsubscribeGate struct {
	io.Writer
	ctx  context.Context
	path string
}

func (gate *unsubscribeGate) Write(frame []byte) (int, error) {
	if gate.path == "" {
		return gate.Writer.Write(frame)
	}
	var response struct {
		Result struct{ Status string }
	}
	if err := json.Unmarshal(frame, &response); err != nil {
		return 0, err
	}
	if response.Result.Status != "unsubscribed" {
		return gate.Writer.Write(frame)
	}
	if err := os.WriteFile(gate.path+".ready", nil, 0o600); err != nil {
		return 0, err
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(gate.path); err == nil {
			gate.path = ""
			return gate.Writer.Write(frame)
		} else if !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}
		select {
		case <-gate.ctx.Done():
			return 0, fmt.Errorf("waiting to release Codex unsubscribe response: %w", gate.ctx.Err())
		case <-ticker.C:
		}
	}
}

func expectsStartupSettings(document *scenario.Document) bool {
	for _, frame := range document.Frames {
		if frame.Direction != scenario.ClientToServer {
			continue
		}
		request, _ := frame.Wire.Member("request")
		subtype, _ := request.Member("subtype")
		name, _ := subtype.String()
		if name == "get_settings" {
			return true
		}
	}
	return false
}

func readScenario(path, provider string, limits scenario.Limits) (*scenario.Document, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	document, readErr := scenario.Read(f, provider, limits)
	return document, errors.Join(readErr, f.Close())
}

type receipt struct {
	Version         int    `json:"version"`
	FullConsumption bool   `json:"fullConsumption"`
	NativeLaunched  bool   `json:"nativeLaunched"`
	Peer            string `json:"peer"`
	Provider        string `json:"provider"`
	Frames          int    `json:"frames"`
	RecordingSHA256 string `json:"recordingSHA256"`
	ClientEOF       bool   `json:"clientEOF"`
}

func writeReceipt(ctx context.Context, path, provider string, document *scenario.Document) error {
	data, err := json.MarshalIndent(receipt{
		Version: 1, FullConsumption: true, NativeLaunched: false,
		Peer: "MASS strict scenario peer", Provider: provider,
		Frames: len(document.Frames), RecordingSHA256: document.SHA256, ClientEOF: true,
	}, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	n, writeErr := f.Write(data)
	if writeErr == nil && n != len(data) {
		writeErr = io.ErrShortWrite
	}
	err = errors.Join(writeErr, f.Close(), ctx.Err())
	if err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}
