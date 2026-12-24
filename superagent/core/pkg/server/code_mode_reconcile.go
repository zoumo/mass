package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/zoumo/agent-sdk-go/processenv"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/runtime"
	mcppkg "github.com/zoumo/mass/superagent/core/pkg/mcp"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

const codeModeCLITimeout = 15 * time.Second

var ansiEscapePattern = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)

type codeModeTarget struct {
	provider   string
	executable string
	implicit   bool
	configDir  string
	env        []string
}

type codeModeTargetKey struct {
	provider  string
	configDir string
}

type codeModeEntrySpec struct {
	name       string
	command    string
	bridgeFile string
	args       []string
}

func (c Config) reconcileCodeModeMCP(ctx context.Context) error {
	if !c.Features.CodeModeCoreTools {
		return nil
	}
	if c.Massd != nil && !isLoopbackMassdEndpoint(c.Massd.Endpoint) {
		return model.Problem("failed_precondition", "refusing to auto-install local "+mcppkg.BridgeServerName+" MCP config for a non-loopback external massd endpoint")
	}
	bin, err := c.resolveCodeModeBinary()
	if err != nil {
		return err
	}
	bridgeFile, err := filepath.Abs(c.MCPBridgeConfigPath())
	if err != nil {
		return model.Problem("unavailable", "cannot resolve MCP bridge config path")
	}
	bridgeFile = filepath.Clean(bridgeFile)
	spec := codeModeEntrySpec{
		name:       mcppkg.BridgeServerName,
		command:    bin,
		bridgeFile: bridgeFile,
		args:       []string{"mcp", "--bridge-file", bridgeFile},
	}
	targets, err := c.codeModeTargets()
	if err != nil {
		return err
	}
	logger := c.HTTPLogger
	if logger == nil {
		logger = slog.Default()
	}
	for _, target := range targets {
		if err := reconcileCodeModeTarget(ctx, target, spec, logger); err != nil {
			return err
		}
	}
	return nil
}

func (c Config) resolveCodeModeBinary() (string, error) {
	bin := c.codeModeBinaryPath
	if bin == "" {
		var err error
		bin, err = os.Executable()
		if err != nil {
			return "", model.Problem("unavailable", "cannot determine superagent executable path")
		}
	}
	if resolved, err := filepath.EvalSymlinks(bin); err == nil {
		bin = resolved
	}
	abs, err := filepath.Abs(bin)
	if err != nil {
		return "", model.Problem("unavailable", "cannot resolve superagent executable path")
	}
	return filepath.Clean(abs), nil
}

func isLoopbackMassdEndpoint(endpoint string) bool {
	resolved, err := client.WebSocketEndpoint(endpoint)
	if err != nil {
		return false
	}
	u, err := url.Parse(resolved)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (c Config) codeModeTargets() ([]codeModeTarget, error) {
	var candidates []codeModeTarget
	seenNames := make(map[string]bool, len(c.Runtimes))
	for _, decl := range c.Runtimes {
		seenNames[decl.Name] = true
		if decl.Type != "codex" && decl.Type != "claude" {
			continue
		}
		if decl.Type == "codex" {
			if _, connect := decl.Config["connect"]; connect {
				// Remote/externally managed Codex app-servers do not load local config.
				continue
			}
		}
		procCfg, err := runtime.ParseProcessConfig(decl.Config)
		if err != nil {
			return nil, model.Problem("invalid_argument", fmt.Sprintf("runtime %q configuration is invalid: %v", decl.Name, err))
		}
		snapshot, err := procCfg.ResolveEnvironment()
		if err != nil {
			return nil, model.Problem("invalid_argument", fmt.Sprintf("runtime %q environment is invalid: %v", decl.Name, err))
		}
		executable, err := resolveRuntimeCLIExecutable(procCfg, snapshot, decl.Type)
		if err != nil {
			return nil, model.Problem("unavailable", fmt.Sprintf("runtime %q executable %q is unavailable", decl.Name, decl.Type))
		}
		configDir, err := effectiveRuntimeConfigDir(decl.Type, snapshot)
		if err != nil {
			return nil, model.Problem("invalid_argument", fmt.Sprintf("runtime %q config directory cannot be resolved", decl.Name))
		}
		candidates = append(candidates, codeModeTarget{
			provider:   decl.Type,
			executable: executable,
			implicit:   false,
			configDir:  configDir,
			env:        snapshot.Entries(),
		})
	}
	// Match massd's default registration of "claude" and "codex" when omitted.
	// For loopback external massd (where runtimes are not listed in Core config),
	// also check the default local providers on PATH.
	for _, name := range []string{"claude", "codex"} {
		if c.Massd == nil && seenNames[name] {
			continue
		}
		snapshot, err := (processenv.Declaration{}).Resolve(nil)
		if err != nil {
			return nil, model.Problem("unavailable", "cannot resolve process environment")
		}
		configDir, err := effectiveRuntimeConfigDir(name, snapshot)
		if err != nil {
			return nil, model.Problem("invalid_argument", fmt.Sprintf("default runtime %q config directory cannot be resolved", name))
		}
		executable, err := resolveRuntimeCLIExecutable(runtime.ProcessConfig{}, snapshot, name)
		if err != nil {
			executable = ""
		}
		candidates = append(candidates, codeModeTarget{
			provider:   name,
			executable: executable,
			implicit:   true,
			configDir:  configDir,
			env:        snapshot.Entries(),
		})
	}

	deduped := make([]codeModeTarget, 0, len(candidates))
	seenTargets := make(map[codeModeTargetKey]bool, len(candidates))
	for _, target := range candidates {
		key := codeModeTargetKey{provider: target.provider, configDir: target.configDir}
		if seenTargets[key] {
			continue
		}
		seenTargets[key] = true
		deduped = append(deduped, target)
	}
	return deduped, nil
}

func resolveRuntimeCLIExecutable(procCfg runtime.ProcessConfig, snapshot processenv.Snapshot, command string) (string, error) {
	if procCfg.Executable != "" {
		return procCfg.Executable, nil
	}
	pathEnv, _ := snapshot.LookupEnv("PATH")
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		candidate := filepath.Join(dir, command)
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() {
			continue
		}
		if info.Mode().Perm()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", errors.New("executable not found on PATH")
}

func effectiveRuntimeConfigDir(provider string, snapshot processenv.Snapshot) (string, error) {
	var raw string
	switch provider {
	case "codex":
		if value, ok := snapshot.LookupEnv("CODEX_HOME"); ok && strings.TrimSpace(value) != "" {
			raw = value
		} else {
			home, err := effectiveHomeDir(snapshot)
			if err != nil {
				return "", err
			}
			raw = filepath.Join(home, ".codex")
		}
	case "claude":
		if value, ok := snapshot.LookupEnv("CLAUDE_CONFIG_DIR"); ok && strings.TrimSpace(value) != "" {
			raw = value
		} else {
			home, err := effectiveHomeDir(snapshot)
			if err != nil {
				return "", err
			}
			raw = home
		}
	default:
		return "", fmt.Errorf("unsupported provider %q", provider)
	}
	return canonicalConfigDir(raw)
}

func effectiveHomeDir(snapshot processenv.Snapshot) (string, error) {
	if home, ok := snapshot.LookupEnv("HOME"); ok && strings.TrimSpace(home) != "" {
		return home, nil
	}
	return os.UserHomeDir()
}

func canonicalConfigDir(raw string) (string, error) {
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved), nil
	}
	// Resolve existing ancestor symlinks (e.g., /var -> /private/var on macOS).
	parent := filepath.Dir(abs)
	if parent != abs {
		if resolvedParent, err := filepath.EvalSymlinks(parent); err == nil {
			return filepath.Clean(filepath.Join(resolvedParent, filepath.Base(abs))), nil
		}
	}
	return abs, nil
}

type mcpEntryState int

const (
	mcpEntryAbsent mcpEntryState = iota
	mcpEntryMatches
	mcpEntryManagedStale
	mcpEntryUnmanaged
)

func reconcileCodeModeTarget(ctx context.Context, target codeModeTarget, spec codeModeEntrySpec, logger *slog.Logger) error {
	if target.executable == "" {
		if target.implicit {
			logger.Warn("skipping global MCP reconciliation for default runtime because CLI is not on PATH", "provider", target.provider)
			return nil
		}
		return model.Problem("unavailable", fmt.Sprintf("CLI executable for %s is unavailable", target.provider))
	}
	// Run native CLIs in an empty temp directory so Claude does not inspect project
	// .mcp.json files or run stdio health checks in a trusted working directory.
	workdir, err := os.MkdirTemp("", "mass-mcp-reconcile-*")
	if err != nil {
		return model.Problem("unavailable", "cannot create temporary directory for MCP reconciliation")
	}
	defer func() { _ = os.RemoveAll(workdir) }()

	state, detail, err := inspectCodeModeEntry(ctx, target, workdir, spec)
	if err != nil {
		return err
	}
	switch state {
	case mcpEntryMatches:
		return nil
	case mcpEntryAbsent:
		return addCodeModeEntry(ctx, target, workdir, spec)
	case mcpEntryManagedStale:
		if err := removeCodeModeEntry(ctx, target, workdir, spec.name); err != nil {
			return err
		}
		if err := addCodeModeEntry(ctx, target, workdir, spec); err != nil {
			return model.Problem("unavailable", fmt.Sprintf("removed stale %s MCP entry for %s (%s) but re-add failed: %v", spec.name, target.provider, target.configDir, err))
		}
		return nil
	case mcpEntryUnmanaged:
		return model.Problem("failed_precondition", fmt.Sprintf("refusing to overwrite unmanaged %s MCP server for %s (%s): %s", spec.name, target.provider, target.configDir, detail))
	default:
		return model.Problem("internal", "unexpected MCP reconciliation state")
	}
}

func runCodeModeCLI(ctx context.Context, executable, workdir string, env []string, args ...string) (stdout, stderr string, err error) {
	cmdCtx, cancel := context.WithTimeout(ctx, codeModeCLITimeout)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, executable, args...)
	cmd.Dir = workdir
	cmd.Env = env
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

func inspectCodeModeEntry(ctx context.Context, target codeModeTarget, workdir string, spec codeModeEntrySpec) (mcpEntryState, string, error) {
	switch target.provider {
	case "codex":
		stdout, stderr, err := runCodeModeCLI(ctx, target.executable, workdir, target.env, "mcp", "get", spec.name, "--json")
		if err != nil {
			if isMissingMCPServerError(stdout, stderr, spec.name) {
				return mcpEntryAbsent, "", nil
			}
			return mcpEntryAbsent, "", model.Problem("unavailable", fmt.Sprintf("codex mcp get %s failed: %s", spec.name, cliFailureSummary(stderr, stdout, err)))
		}
		return classifyCodexMCPEntry(stdout, spec)
	case "claude":
		stdout, stderr, err := runCodeModeCLI(ctx, target.executable, workdir, target.env, "mcp", "get", spec.name)
		if err != nil {
			if isMissingMCPServerError(stdout, stderr, spec.name) {
				return mcpEntryAbsent, "", nil
			}
			return mcpEntryAbsent, "", model.Problem("unavailable", fmt.Sprintf("claude mcp get %s failed: %s", spec.name, cliFailureSummary(stderr, stdout, err)))
		}
		return classifyClaudeMCPEntry(stdout, spec)
	default:
		return mcpEntryAbsent, "", model.Problem("invalid_argument", fmt.Sprintf("unsupported MCP provider %q", target.provider))
	}
}

func addCodeModeEntry(ctx context.Context, target codeModeTarget, workdir string, spec codeModeEntrySpec) error {
	var args []string
	switch target.provider {
	case "codex":
		args = append([]string{"mcp", "add", spec.name, "--", spec.command}, spec.args...)
	case "claude":
		args = append([]string{"mcp", "add", "-s", "user", spec.name, "--", spec.command}, spec.args...)
	default:
		return model.Problem("invalid_argument", fmt.Sprintf("unsupported MCP provider %q", target.provider))
	}
	stdout, stderr, err := runCodeModeCLI(ctx, target.executable, workdir, target.env, args...)
	if err != nil {
		return model.Problem("unavailable", fmt.Sprintf("%s mcp add %s failed: %s", target.provider, spec.name, cliFailureSummary(stderr, stdout, err)))
	}
	return nil
}

func removeCodeModeEntry(ctx context.Context, target codeModeTarget, workdir, name string) error {
	var args []string
	switch target.provider {
	case "codex":
		args = []string{"mcp", "remove", name}
	case "claude":
		args = []string{"mcp", "remove", "-s", "user", name}
	default:
		return model.Problem("invalid_argument", fmt.Sprintf("unsupported MCP provider %q", target.provider))
	}
	stdout, stderr, err := runCodeModeCLI(ctx, target.executable, workdir, target.env, args...)
	if err != nil {
		return model.Problem("unavailable", fmt.Sprintf("%s mcp remove %s failed: %s", target.provider, name, cliFailureSummary(stderr, stdout, err)))
	}
	return nil
}

func isMissingMCPServerError(stdout, stderr, name string) bool {
	combined := strings.ToLower(stripANSI(stdout + "\n" + stderr))
	return strings.Contains(combined, "no mcp server named") && strings.Contains(combined, strings.ToLower(name))
}

func cliFailureSummary(stderr, stdout string, err error) string {
	text := strings.TrimSpace(stripANSI(stderr))
	if text == "" {
		text = strings.TrimSpace(stripANSI(stdout))
	}
	if text == "" {
		return err.Error()
	}
	return text
}

func stripANSI(s string) string {
	return ansiEscapePattern.ReplaceAllString(s, "")
}

type codexMCPGetOutput struct {
	Name      string            `json:"name"`
	Enabled   *bool             `json:"enabled"`
	Transport codexMCPTransport `json:"transport"`
}

type codexMCPTransport struct {
	Type    string            `json:"type"`
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
	EnvVars []string          `json:"env_vars"`
	Cwd     *string           `json:"cwd"`
	URL     string            `json:"url"`
}

func classifyCodexMCPEntry(raw string, spec codeModeEntrySpec) (mcpEntryState, string, error) {
	var parsed codexMCPGetOutput
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return mcpEntryAbsent, "", model.Problem("unavailable", "invalid JSON output from codex mcp get")
	}
	if parsed.Name != "" && parsed.Name != spec.name {
		return mcpEntryUnmanaged, fmt.Sprintf("server name mismatch: got %q, want %q", parsed.Name, spec.name), nil
	}
	t := parsed.Transport
	if t.Type != "stdio" {
		return mcpEntryUnmanaged, fmt.Sprintf("transport is %q, expected stdio", t.Type), nil
	}
	if len(t.Env) > 0 || len(t.EnvVars) > 0 || (t.Cwd != nil && *t.Cwd != "") || t.URL != "" {
		return mcpEntryUnmanaged, "entry contains custom environment, cwd, or URL settings", nil
	}
	enabled := parsed.Enabled == nil || *parsed.Enabled
	if enabled && t.Command == spec.command && slices.Equal(t.Args, spec.args) {
		return mcpEntryMatches, "", nil
	}
	bridgeFile, ok := parseManagedBridgeArgsSlice(t.Args)
	if !ok || !isOwnedStaleCodeModeEntry(t.Command, bridgeFile, spec, !enabled) {
		return mcpEntryUnmanaged, "command does not match Superagent Code Mode MCP format", nil
	}
	return mcpEntryManagedStale, "", nil
}

func classifyClaudeMCPEntry(raw string, spec codeModeEntrySpec) (mcpEntryState, string, error) {
	clean := strings.ReplaceAll(stripANSI(raw), "\r", "")
	var scope, transport, command, argsRaw, urlValue string
	var hasEnv bool
	for line := range strings.SplitSeq(clean, "\n") {
		trimmed := strings.TrimSpace(line)
		key, value, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.TrimSpace(value)
		switch key {
		case "scope":
			scope = value
		case "type":
			transport = strings.ToLower(value)
		case "command":
			command = value
		case "args":
			argsRaw = value
		case "url":
			urlValue = value
		case "env", "environment":
			if value != "" && !strings.EqualFold(value, "(none)") && value != "{}" {
				hasEnv = true
			}
		}
	}
	if scope != "" && !strings.HasPrefix(strings.ToLower(scope), "user") {
		return mcpEntryUnmanaged, fmt.Sprintf("scope is %q, expected user config", scope), nil
	}
	if transport != "stdio" || urlValue != "" {
		return mcpEntryUnmanaged, fmt.Sprintf("transport is %q, expected stdio", transport), nil
	}
	if hasEnv {
		return mcpEntryUnmanaged, "entry contains custom environment settings", nil
	}
	if command == spec.command && argsRaw == "mcp --bridge-file "+spec.bridgeFile {
		return mcpEntryMatches, "", nil
	}
	bridgeFile, ok := parseManagedBridgeArgsLine(argsRaw, spec.bridgeFile)
	if !ok || !isOwnedStaleCodeModeEntry(command, bridgeFile, spec, false) {
		return mcpEntryUnmanaged, "command does not match Superagent Code Mode MCP format", nil
	}
	return mcpEntryManagedStale, "", nil
}

func parseManagedBridgeArgsSlice(args []string) (string, bool) {
	if len(args) != 3 || args[0] != "mcp" || args[1] != "--bridge-file" {
		return "", false
	}
	bridgeFile := strings.TrimSpace(args[2])
	if bridgeFile == "" || strings.HasPrefix(bridgeFile, "-") {
		return "", false
	}
	return bridgeFile, true
}

func isOwnedStaleCodeModeEntry(existingCmd, existingBridgeFile string, spec codeModeEntrySpec, disabled bool) bool {
	if existingCmd == "" || existingBridgeFile == "" {
		return false
	}
	if disabled && existingCmd == spec.command && existingBridgeFile == spec.bridgeFile {
		return true
	}
	// Same installed binary switching dataDir.
	if existingCmd == spec.command && filepath.Base(existingBridgeFile) == mcppkg.BridgeFileName {
		return true
	}
	// Binary moved/upgraded while pointing at this Core's exact bridge file.
	existingBase := filepath.Base(existingCmd)
	return existingBridgeFile == spec.bridgeFile && (existingBase == filepath.Base(spec.command) || existingBase == "superagent")
}

func parseManagedBridgeArgsLine(raw, expectedBridgeFile string) (string, bool) {
	const prefix = "mcp --bridge-file "
	if !strings.HasPrefix(raw, prefix) {
		return "", false
	}
	bridgeFile := strings.TrimSpace(strings.TrimPrefix(raw, prefix))
	if bridgeFile == "" || strings.HasPrefix(bridgeFile, "-") {
		return "", false
	}
	if expectedBridgeFile != "" && bridgeFile == expectedBridgeFile {
		return bridgeFile, true
	}
	// Reject extra CLI flags appended after the bridge file path.
	if strings.Contains(bridgeFile, " -") {
		return "", false
	}
	return bridgeFile, true
}
