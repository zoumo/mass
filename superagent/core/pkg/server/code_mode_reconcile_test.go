package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/massd"
	mcppkg "github.com/zoumo/mass/superagent/core/pkg/mcp"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

type fakeMCPCall struct {
	Provider  string   `json:"provider"`
	Args      []string `json:"args"`
	ConfigDir string   `json:"configDir"`
	Cwd       string   `json:"cwd"`
}

type fakeMCPState struct {
	Present   bool              `json:"present"`
	Scope     string            `json:"scope,omitempty"`
	Transport string            `json:"transport,omitempty"`
	Enabled   *bool             `json:"enabled,omitempty"`
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	URL       string            `json:"url,omitempty"`
	GetErr    string            `json:"getErr,omitempty"`
}

type fakeMCPCLIEnv struct {
	binDir    string
	codexBin  string
	claudeBin string
	logPath   string
	stateDir  string
}

func newFakeMCPCLIEnv(t *testing.T) fakeMCPCLIEnv {
	t.Helper()
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	stateDir := filepath.Join(root, "state")
	require.NoError(t, os.MkdirAll(binDir, 0o700))
	require.NoError(t, os.MkdirAll(stateDir, 0o700))
	logPath := filepath.Join(root, "calls.jsonl")

	python3, err := exec.LookPath("python3")
	require.NoError(t, err)
	helperPath := filepath.Join(root, "fake_cli.py")
	script := "#!" + python3 + "\n" + `import json, os, sys

provider = os.path.basename(sys.argv[0])
args = sys.argv[1:]
log_path = os.environ["FAKE_MCP_LOG"]
state_dir = os.environ["FAKE_MCP_STATE_DIR"]

if provider == "codex":
    cfg_dir = os.environ.get("CODEX_HOME") or os.path.join(os.environ.get("HOME", ""), ".codex")
else:
    cfg_dir = os.environ.get("CLAUDE_CONFIG_DIR") or os.environ.get("HOME", "")

cfg_dir = os.path.realpath(cfg_dir)
key = provider + "_" + cfg_dir.replace("/", "_") + ".json"
state_path = os.path.join(state_dir, key)

with open(log_path, "a", encoding="utf-8") as f:
    f.write(json.dumps({
        "provider": provider,
        "args": args,
        "configDir": cfg_dir,
        "cwd": os.getcwd(),
    }) + "\n")

def load_state():
    if not os.path.exists(state_path):
        return {"present": False}
    with open(state_path, "r", encoding="utf-8") as f:
        return json.load(f)

def save_state(state):
    with open(state_path, "w", encoding="utf-8") as f:
        json.dump(state, f)

if len(args) >= 2 and args[0] == "mcp" and args[1] == "get":
    name = args[2]
    state = load_state()
    if state.get("getErr"):
        sys.stderr.write(state["getErr"] + "\n")
        sys.exit(1)
    if not state.get("present"):
        if provider == "codex":
            sys.stderr.write(f"Error: No MCP server named '{name}' found.\n")
        else:
            sys.stderr.write(f'No MCP server named "{name}". Run claude mcp add to add one.\n')
        sys.exit(1)
    transport = state.get("transport", "stdio")
    if provider == "codex":
        out = {
            "name": name,
            "enabled": state.get("enabled", True),
            "disabled_reason": None,
            "transport": {
                "type": transport,
                "command": state.get("command", ""),
                "args": state.get("args", []),
                "env": state.get("env"),
                "env_vars": [],
                "cwd": None,
                "url": state.get("url", ""),
            },
        }
        sys.stdout.write(json.dumps(out, indent=2) + "\n")
    else:
        scope = state.get("scope", "User config (available in all your projects)")
        lines = [
            f"{name}:",
            f"  Scope: {scope}",
            "  Status: - Not checked (folder not trusted; run claude here)",
            f"  Type: {transport}",
        ]
        if state.get("url"):
            lines.append(f"  URL: {state['url']}")
        else:
            lines.append(f"  Command: {state.get('command', '')}")
            lines.append(f"  Args: {' '.join(state.get('args', []))}")
        if state.get("env"):
            lines.append(f"  Env: {json.dumps(state['env'])}")
        sys.stdout.write("\n".join(lines) + "\n")
    sys.exit(0)

if len(args) >= 2 and args[0] == "mcp" and args[1] == "add":
    sep = args.index("--")
    name = args[sep - 1]
    command = args[sep + 1]
    cmd_args = args[sep + 2:]
    save_state({
        "present": True,
        "scope": "User config (available in all your projects)",
        "transport": "stdio",
        "enabled": True,
        "command": command,
        "args": cmd_args,
    })
    sys.exit(0)

if len(args) >= 2 and args[0] == "mcp" and args[1] == "remove":
    save_state({"present": False})
    sys.exit(0)

sys.stderr.write(f"unexpected args: {args}\n")
sys.exit(2)
`
	require.NoError(t, os.WriteFile(helperPath, []byte(script), 0o700))

	codexBin := filepath.Join(binDir, "codex")
	claudeBin := filepath.Join(binDir, "claude")
	require.NoError(t, os.Symlink(helperPath, codexBin))
	require.NoError(t, os.Symlink(helperPath, claudeBin))

	t.Setenv("FAKE_MCP_LOG", logPath)
	t.Setenv("FAKE_MCP_STATE_DIR", stateDir)
	return fakeMCPCLIEnv{
		binDir:    binDir,
		codexBin:  codexBin,
		claudeBin: claudeBin,
		logPath:   logPath,
		stateDir:  stateDir,
	}
}

func (e fakeMCPCLIEnv) setState(t *testing.T, provider, configDir string, state fakeMCPState) {
	t.Helper()
	resolved, err := canonicalConfigDir(configDir)
	require.NoError(t, err)
	key := provider + "_" + strings.ReplaceAll(resolved, "/", "_") + ".json"
	raw, err := json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(e.stateDir, key), raw, 0o600))
}

func (e fakeMCPCLIEnv) getState(t *testing.T, provider, configDir string) fakeMCPState {
	t.Helper()
	resolved, err := canonicalConfigDir(configDir)
	require.NoError(t, err)
	key := provider + "_" + strings.ReplaceAll(resolved, "/", "_") + ".json"
	raw, err := os.ReadFile(filepath.Join(e.stateDir, key))
	require.NoError(t, err)
	var state fakeMCPState
	require.NoError(t, json.Unmarshal(raw, &state))
	return state
}

func (e fakeMCPCLIEnv) calls(t *testing.T) []fakeMCPCall {
	t.Helper()
	raw, err := os.ReadFile(e.logPath)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	var out []fakeMCPCall
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var call fakeMCPCall
		require.NoError(t, json.Unmarshal([]byte(line), &call))
		out = append(out, call)
	}
	return out
}

func (e fakeMCPCLIEnv) resetCalls(t *testing.T) {
	t.Helper()
	if err := os.Remove(e.logPath); err != nil && !os.IsNotExist(err) {
		require.NoError(t, err)
	}
}

func isolateHostEnv(t *testing.T, binDir string) (homeDir, codexHome, claudeDir string) {
	t.Helper()
	root := t.TempDir()
	homeDir = filepath.Join(root, "home")
	codexHome = filepath.Join(root, "codex-home")
	claudeDir = filepath.Join(root, "claude-config")
	require.NoError(t, os.MkdirAll(homeDir, 0o700))
	require.NoError(t, os.MkdirAll(codexHome, 0o700))
	require.NoError(t, os.MkdirAll(claudeDir, 0o700))
	t.Setenv("HOME", homeDir)
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	t.Setenv("PATH", binDir)
	return homeDir, codexHome, claudeDir
}

func fakeSuperagentBinary(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o700))
	resolved, err := filepath.EvalSymlinks(path)
	require.NoError(t, err)
	return resolved
}

func callActions(calls []fakeMCPCall) []string {
	actions := make([]string, 0, len(calls))
	for _, c := range calls {
		if len(c.Args) >= 2 {
			actions = append(actions, c.Provider+":"+c.Args[0]+":"+c.Args[1])
		} else {
			actions = append(actions, c.Provider+":"+strings.Join(c.Args, " "))
		}
	}
	return actions
}

func TestCodeModeReconcileInstallAndIdempotency(t *testing.T) {
	env := newFakeMCPCLIEnv(t)
	_, codexHome, claudeDir := isolateHostEnv(t, env.binDir)
	binPath := fakeSuperagentBinary(t, "superagent")

	cfg := testStoreConfig(t)
	cfg.Features.CodeModeCoreTools = true
	cfg.codeModeBinaryPath = binPath
	bridgeFile := cfg.MCPBridgeConfigPath()

	// First run installs both Claude and Codex.
	require.NoError(t, cfg.reconcileCodeModeMCP(t.Context()))
	calls := env.calls(t)
	require.Equal(t, []string{
		"claude:mcp:get",
		"claude:mcp:add",
		"codex:mcp:get",
		"codex:mcp:add",
	}, callActions(calls))

	// Both CLI invocations run in temporary directories outside workspace.
	for _, c := range calls {
		require.Contains(t, filepath.Base(c.Cwd), "mass-mcp-reconcile-")
	}

	codexState := env.getState(t, "codex", codexHome)
	require.True(t, codexState.Present)
	require.Equal(t, binPath, codexState.Command)
	require.Equal(t, []string{"mcp", "--bridge-file", bridgeFile}, codexState.Args)

	claudeState := env.getState(t, "claude", claudeDir)
	require.True(t, claudeState.Present)
	require.Equal(t, binPath, claudeState.Command)
	require.Equal(t, []string{"mcp", "--bridge-file", bridgeFile}, claudeState.Args)

	// Verify exact CLI flags for add.
	require.Equal(t, []string{"mcp", "add", "-s", "user", mcppkg.BridgeServerName, "--", binPath, "mcp", "--bridge-file", bridgeFile}, calls[1].Args)
	require.Equal(t, []string{"mcp", "add", mcppkg.BridgeServerName, "--", binPath, "mcp", "--bridge-file", bridgeFile}, calls[3].Args)

	// Second run is strictly idempotent: only `get`, zero `add` or `remove`.
	env.resetCalls(t)
	require.NoError(t, cfg.reconcileCodeModeMCP(t.Context()))
	require.Equal(t, []string{
		"claude:mcp:get",
		"codex:mcp:get",
	}, callActions(env.calls(t)))
}

func TestClassifyClaudeMCPEntryAllowsDashInExpectedBridgePath(t *testing.T) {
	spec := codeModeEntrySpec{
		name:       mcppkg.BridgeServerName,
		command:    "/usr/local/bin/superagent",
		bridgeFile: "/tmp/my - work/mcp-bridge.json",
		args:       []string{"mcp", "--bridge-file", "/tmp/my - work/mcp-bridge.json"},
	}
	raw := strings.Join([]string{
		spec.name + ":",
		"  Scope: User config (available in all your projects)",
		"  Type: stdio",
		"  Command: " + spec.command,
		"  Args: mcp --bridge-file " + spec.bridgeFile,
	}, "\n")
	state, reason, err := classifyClaudeMCPEntry(raw, spec)
	require.NoError(t, err)
	require.Empty(t, reason)
	require.Equal(t, mcpEntryMatches, state)

	// Extra flag after the expected path must still be rejected as unmanaged.
	extra := raw + " --extra"
	state, _, err = classifyClaudeMCPEntry(extra, spec)
	require.NoError(t, err)
	require.Equal(t, mcpEntryUnmanaged, state)
}

func TestCodeModeReconcileRenamedBinaryIdempotency(t *testing.T) {
	env := newFakeMCPCLIEnv(t)
	_, codexHome, claudeDir := isolateHostEnv(t, env.binDir)
	binPath := fakeSuperagentBinary(t, "mass-core")

	cfg := testStoreConfig(t)
	cfg.Features.CodeModeCoreTools = true
	cfg.codeModeBinaryPath = binPath
	bridgeFile := cfg.MCPBridgeConfigPath()

	// Startup #1 installs the renamed binary entry.
	require.NoError(t, cfg.reconcileCodeModeMCP(t.Context()))
	require.Equal(t, []string{
		"claude:mcp:get",
		"claude:mcp:add",
		"codex:mcp:get",
		"codex:mcp:add",
	}, callActions(env.calls(t)))
	require.Equal(t, binPath, env.getState(t, "codex", codexHome).Command)
	require.Equal(t, []string{"mcp", "--bridge-file", bridgeFile}, env.getState(t, "codex", codexHome).Args)
	require.Equal(t, binPath, env.getState(t, "claude", claudeDir).Command)
	require.Equal(t, []string{"mcp", "--bridge-file", bridgeFile}, env.getState(t, "claude", claudeDir).Args)

	// Startup #2 matches with zero remove/add invocations.
	env.resetCalls(t)
	require.NoError(t, cfg.reconcileCodeModeMCP(t.Context()))
	require.Equal(t, []string{
		"claude:mcp:get",
		"codex:mcp:get",
	}, callActions(env.calls(t)))
}

func TestCodeModeReconcileUpdatesStaleManagedEntries(t *testing.T) {
	t.Run("binary moved with matching basename", func(t *testing.T) {
		env := newFakeMCPCLIEnv(t)
		_, codexHome, claudeDir := isolateHostEnv(t, env.binDir)
		oldBin := fakeSuperagentBinary(t, "mass-core")
		newBin := fakeSuperagentBinary(t, "mass-core")

		cfg := testStoreConfig(t)
		cfg.Features.CodeModeCoreTools = true
		cfg.codeModeBinaryPath = newBin
		bridgeFile := cfg.MCPBridgeConfigPath()

		env.setState(t, "codex", codexHome, fakeMCPState{
			Present: true, Transport: "stdio", Command: oldBin, Args: []string{"mcp", "--bridge-file", bridgeFile},
		})
		env.setState(t, "claude", claudeDir, fakeMCPState{
			Present: true, Transport: "stdio", Command: oldBin, Args: []string{"mcp", "--bridge-file", bridgeFile},
		})

		require.NoError(t, cfg.reconcileCodeModeMCP(t.Context()))
		require.Equal(t, []string{
			"claude:mcp:get",
			"claude:mcp:remove",
			"claude:mcp:add",
			"codex:mcp:get",
			"codex:mcp:remove",
			"codex:mcp:add",
		}, callActions(env.calls(t)))
		require.Equal(t, newBin, env.getState(t, "codex", codexHome).Command)
		require.Equal(t, newBin, env.getState(t, "claude", claudeDir).Command)
	})

	t.Run("binary upgraded from superagent basename", func(t *testing.T) {
		env := newFakeMCPCLIEnv(t)
		_, codexHome, claudeDir := isolateHostEnv(t, env.binDir)
		oldBin := fakeSuperagentBinary(t, "superagent")
		newBin := fakeSuperagentBinary(t, "mass-core")

		cfg := testStoreConfig(t)
		cfg.Features.CodeModeCoreTools = true
		cfg.codeModeBinaryPath = newBin
		bridgeFile := cfg.MCPBridgeConfigPath()

		env.setState(t, "codex", codexHome, fakeMCPState{
			Present: true, Transport: "stdio", Command: oldBin, Args: []string{"mcp", "--bridge-file", bridgeFile},
		})
		env.setState(t, "claude", claudeDir, fakeMCPState{
			Present: true, Transport: "stdio", Command: oldBin, Args: []string{"mcp", "--bridge-file", bridgeFile},
		})

		require.NoError(t, cfg.reconcileCodeModeMCP(t.Context()))
		require.Equal(t, []string{
			"claude:mcp:get",
			"claude:mcp:remove",
			"claude:mcp:add",
			"codex:mcp:get",
			"codex:mcp:remove",
			"codex:mcp:add",
		}, callActions(env.calls(t)))
		require.Equal(t, newBin, env.getState(t, "codex", codexHome).Command)
		require.Equal(t, newBin, env.getState(t, "claude", claudeDir).Command)
	})

	t.Run("bridge file path changed", func(t *testing.T) {
		env := newFakeMCPCLIEnv(t)
		_, codexHome, claudeDir := isolateHostEnv(t, env.binDir)
		binPath := fakeSuperagentBinary(t, "superagent")

		cfg := testStoreConfig(t)
		cfg.Features.CodeModeCoreTools = true
		cfg.codeModeBinaryPath = binPath
		oldBridge := filepath.Join(t.TempDir(), mcppkg.BridgeFileName)

		env.setState(t, "codex", codexHome, fakeMCPState{
			Present: true, Transport: "stdio", Command: binPath, Args: []string{"mcp", "--bridge-file", oldBridge},
		})
		env.setState(t, "claude", claudeDir, fakeMCPState{
			Present: true, Transport: "stdio", Command: binPath, Args: []string{"mcp", "--bridge-file", oldBridge},
		})

		require.NoError(t, cfg.reconcileCodeModeMCP(t.Context()))
		require.Equal(t, []string{"mcp", "--bridge-file", cfg.MCPBridgeConfigPath()}, env.getState(t, "codex", codexHome).Args)
		require.Equal(t, []string{"mcp", "--bridge-file", cfg.MCPBridgeConfigPath()}, env.getState(t, "claude", claudeDir).Args)
	})

	t.Run("codex disabled exact entry re-enabled", func(t *testing.T) {
		env := newFakeMCPCLIEnv(t)
		_, codexHome, claudeDir := isolateHostEnv(t, env.binDir)
		binPath := fakeSuperagentBinary(t, "mass-core")

		cfg := testStoreConfig(t)
		cfg.Features.CodeModeCoreTools = true
		cfg.codeModeBinaryPath = binPath
		bridgeFile := cfg.MCPBridgeConfigPath()
		disabled := false

		env.setState(t, "codex", codexHome, fakeMCPState{
			Present: true, Enabled: &disabled, Transport: "stdio", Command: binPath, Args: []string{"mcp", "--bridge-file", bridgeFile},
		})
		env.setState(t, "claude", claudeDir, fakeMCPState{
			Present: true, Transport: "stdio", Command: binPath, Args: []string{"mcp", "--bridge-file", bridgeFile},
		})

		require.NoError(t, cfg.reconcileCodeModeMCP(t.Context()))
		require.Equal(t, []string{
			"claude:mcp:get",
			"codex:mcp:get",
			"codex:mcp:remove",
			"codex:mcp:add",
		}, callActions(env.calls(t)))
		state := env.getState(t, "codex", codexHome)
		require.True(t, state.Present)
		require.NotNil(t, state.Enabled)
		require.True(t, *state.Enabled)
	})
}

func TestCodeModeReconcileRefusesUnmanagedConflicts(t *testing.T) {
	cases := []struct {
		name     string
		provider string
		state    func(bridgeFile string) fakeMCPState
	}{
		{
			name:     "codex non-superagent command",
			provider: "codex",
			state: func(string) fakeMCPState {
				return fakeMCPState{Present: true, Transport: "stdio", Command: "/usr/bin/node", Args: []string{"server.js"}}
			},
		},
		{
			name:     "codex http transport",
			provider: "codex",
			state: func(string) fakeMCPState {
				return fakeMCPState{Present: true, Transport: "http", URL: "https://example.com/mcp"}
			},
		},
		{
			name:     "codex superagent without bridge-file",
			provider: "codex",
			state: func(string) fakeMCPState {
				return fakeMCPState{Present: true, Transport: "stdio", Command: "/usr/local/bin/superagent", Args: []string{"serve"}}
			},
		},
		{
			name:     "codex managed with custom env",
			provider: "codex",
			state: func(string) fakeMCPState {
				return fakeMCPState{Present: true, Transport: "stdio", Command: "/usr/local/bin/superagent", Args: []string{"mcp", "--bridge-file", "/tmp/b.json"}, Env: map[string]string{"FOO": "bar"}}
			},
		},
		{
			name:     "codex wrapper with custom bridge",
			provider: "codex",
			state: func(string) fakeMCPState {
				return fakeMCPState{Present: true, Transport: "stdio", Command: "/opt/custom/superagent-wrapper", Args: []string{"mcp", "--bridge-file", "/custom.json"}}
			},
		},
		{
			name:     "codex wrapper with current bridge",
			provider: "codex",
			state: func(bridgeFile string) fakeMCPState {
				return fakeMCPState{Present: true, Transport: "stdio", Command: "/opt/custom/superagent-wrapper", Args: []string{"mcp", "--bridge-file", bridgeFile}}
			},
		},
		{
			name:     "codex other superagent with custom bridge",
			provider: "codex",
			state: func(string) fakeMCPState {
				return fakeMCPState{Present: true, Transport: "stdio", Command: "/usr/local/bin/superagent", Args: []string{"mcp", "--bridge-file", "/custom.json"}}
			},
		},
		{
			name:     "claude non-user scope",
			provider: "claude",
			state: func(string) fakeMCPState {
				return fakeMCPState{Present: true, Scope: "Project config (shared via .mcp.json)", Transport: "stdio", Command: "/usr/local/bin/superagent", Args: []string{"mcp", "--bridge-file", "/tmp/b.json"}}
			},
		},
		{
			name:     "claude http transport",
			provider: "claude",
			state: func(string) fakeMCPState {
				return fakeMCPState{Present: true, Transport: "http", URL: "https://example.com/mcp"}
			},
		},
		{
			name:     "claude non-superagent command",
			provider: "claude",
			state: func(string) fakeMCPState {
				return fakeMCPState{Present: true, Transport: "stdio", Command: "/usr/bin/python3", Args: []string{"mcp", "--bridge-file", "/tmp/b.json"}}
			},
		},
		{
			name:     "claude extra flag",
			provider: "claude",
			state: func(string) fakeMCPState {
				return fakeMCPState{Present: true, Transport: "stdio", Command: "/usr/local/bin/superagent", Args: []string{"mcp", "--bridge-file", "/tmp/b.json", "--extra"}}
			},
		},
		{
			name:     "claude wrapper with custom bridge",
			provider: "claude",
			state: func(string) fakeMCPState {
				return fakeMCPState{Present: true, Transport: "stdio", Command: "/opt/custom/superagent-wrapper", Args: []string{"mcp", "--bridge-file", "/custom.json"}}
			},
		},
		{
			name:     "claude wrapper with current bridge",
			provider: "claude",
			state: func(bridgeFile string) fakeMCPState {
				return fakeMCPState{Present: true, Transport: "stdio", Command: "/opt/custom/superagent-wrapper", Args: []string{"mcp", "--bridge-file", bridgeFile}}
			},
		},
		{
			name:     "claude other superagent with custom bridge",
			provider: "claude",
			state: func(string) fakeMCPState {
				return fakeMCPState{Present: true, Transport: "stdio", Command: "/usr/local/bin/superagent", Args: []string{"mcp", "--bridge-file", "/custom.json"}}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newFakeMCPCLIEnv(t)
			_, codexHome, claudeDir := isolateHostEnv(t, env.binDir)
			binPath := fakeSuperagentBinary(t, "superagent")

			cfg := testStoreConfig(t)
			cfg.Features.CodeModeCoreTools = true
			cfg.codeModeBinaryPath = binPath
			targetDir := codexHome
			if tc.provider == "claude" {
				targetDir = claudeDir
			}
			env.setState(t, tc.provider, targetDir, tc.state(cfg.MCPBridgeConfigPath()))
			// Pin the other provider to exact match so we isolate the conflict.
			if tc.provider == "codex" {
				env.setState(t, "claude", claudeDir, fakeMCPState{
					Present: true, Transport: "stdio", Command: binPath, Args: []string{"mcp", "--bridge-file", cfg.MCPBridgeConfigPath()},
				})
			} else {
				env.setState(t, "codex", codexHome, fakeMCPState{
					Present: true, Transport: "stdio", Command: binPath, Args: []string{"mcp", "--bridge-file", cfg.MCPBridgeConfigPath()},
				})
			}

			err := cfg.reconcileCodeModeMCP(t.Context())
			var problem *model.Error
			require.ErrorAs(t, err, &problem)
			require.Equal(t, "failed_precondition", problem.Code)
			require.Contains(t, err.Error(), "refusing to overwrite unmanaged")
			for _, c := range env.calls(t) {
				require.NotEqual(t, "remove", c.Args[1])
				require.NotEqual(t, "add", c.Args[1])
			}
		})
	}
}

func TestCodeModeReconcileSkipsWhenFlagDisabled(t *testing.T) {
	env := newFakeMCPCLIEnv(t)
	isolateHostEnv(t, env.binDir)
	binPath := fakeSuperagentBinary(t, "superagent")

	cfg := testStoreConfig(t)
	cfg.Features.CodeModeCoreTools = false
	cfg.codeModeBinaryPath = binPath
	require.NoError(t, cfg.reconcileCodeModeMCP(t.Context()))
	require.Empty(t, env.calls(t))
}

func TestCodeModeReconcileRejectsNonLoopbackExternalMassd(t *testing.T) {
	env := newFakeMCPCLIEnv(t)
	isolateHostEnv(t, env.binDir)

	for _, endpoint := range []string{
		"wss://mass.example.com/jsonrpc",
		"ws://10.0.0.5:24370/jsonrpc",
	} {
		t.Run(endpoint, func(t *testing.T) {
			cfg := testStoreConfig(t)
			cfg.Features.CodeModeCoreTools = true
			cfg.Massd = &MassdConfig{Endpoint: endpoint}

			err := cfg.reconcileCodeModeMCP(t.Context())
			var problem *model.Error
			require.ErrorAs(t, err, &problem)
			require.Equal(t, "failed_precondition", problem.Code)
			require.Contains(t, err.Error(), "non-loopback")
			require.Empty(t, env.calls(t))
		})
	}

	require.True(t, isLoopbackMassdEndpoint("ws://127.0.0.1:24370/jsonrpc"))
	require.True(t, isLoopbackMassdEndpoint("ws://[::1]:24370/jsonrpc"))
	require.True(t, isLoopbackMassdEndpoint("ws://localhost:24370/jsonrpc"))
	require.False(t, isLoopbackMassdEndpoint("wss://mass.example.com/jsonrpc"))
}

func TestCodeModeReconcileDeduplicatesSharedConfigDirsAndSkipsConnect(t *testing.T) {
	env := newFakeMCPCLIEnv(t)
	_, _, _ = isolateHostEnv(t, env.binDir)
	binPath := fakeSuperagentBinary(t, "superagent")

	sharedCodex := filepath.Join(t.TempDir(), "shared-codex")
	otherCodex := filepath.Join(t.TempDir(), "other-codex")
	sharedClaude := filepath.Join(t.TempDir(), "shared-claude")
	require.NoError(t, os.MkdirAll(sharedCodex, 0o700))
	require.NoError(t, os.MkdirAll(otherCodex, 0o700))
	require.NoError(t, os.MkdirAll(sharedClaude, 0o700))

	cfg := testStoreConfig(t)
	cfg.Features.CodeModeCoreTools = true
	cfg.codeModeBinaryPath = binPath
	cfg.Runtimes = []massd.RuntimeDeclaration{
		{
			Name: "codex",
			Type: "codex",
			Config: map[string]any{
				"launch": map[string]any{
					"executable": env.codexBin,
					"env":        []any{map[string]any{"name": "CODEX_HOME", "value": sharedCodex}},
				},
			},
		},
		{
			Name: "codex-dup",
			Type: "codex",
			Config: map[string]any{
				"launch": map[string]any{
					"executable": env.codexBin,
					"env":        []any{map[string]any{"name": "CODEX_HOME", "value": sharedCodex}},
				},
			},
		},
		{
			Name: "codex-other",
			Type: "codex",
			Config: map[string]any{
				"launch": map[string]any{
					"executable": env.codexBin,
					"env":        []any{map[string]any{"name": "CODEX_HOME", "value": otherCodex}},
				},
			},
		},
		{
			Name: "codex-remote",
			Type: "codex",
			Config: map[string]any{
				"connect": map[string]any{"url": "wss://remote-codex.example.com"},
			},
		},
		{
			Name: "claude",
			Type: "claude",
			Config: map[string]any{
				"launch": map[string]any{
					"executable": env.claudeBin,
					"env":        []any{map[string]any{"name": "CLAUDE_CONFIG_DIR", "value": sharedClaude}},
				},
			},
		},
		{
			Name: "claude-dup",
			Type: "claude",
			Config: map[string]any{
				"launch": map[string]any{
					"executable": env.claudeBin,
					"env":        []any{map[string]any{"name": "CLAUDE_CONFIG_DIR", "value": sharedClaude}},
				},
			},
		},
	}

	require.NoError(t, cfg.reconcileCodeModeMCP(t.Context()))
	calls := env.calls(t)
	var addDirs []string
	for _, c := range calls {
		if len(c.Args) >= 2 && c.Args[1] == "add" {
			addDirs = append(addDirs, c.Provider+":"+c.ConfigDir)
		}
	}
	resolvedSharedCodex, err := canonicalConfigDir(sharedCodex)
	require.NoError(t, err)
	resolvedOtherCodex, err := canonicalConfigDir(otherCodex)
	require.NoError(t, err)
	resolvedSharedClaude, err := canonicalConfigDir(sharedClaude)
	require.NoError(t, err)

	slices.Sort(addDirs)
	want := []string{
		"claude:" + resolvedSharedClaude,
		"codex:" + resolvedOtherCodex,
		"codex:" + resolvedSharedCodex,
	}
	slices.Sort(want)
	require.Equal(t, want, addDirs)
}

func TestCodeModeReconcileDoesNotMaskCLIGetError(t *testing.T) {
	env := newFakeMCPCLIEnv(t)
	_, codexHome, claudeDir := isolateHostEnv(t, env.binDir)
	binPath := fakeSuperagentBinary(t, "superagent")

	cfg := testStoreConfig(t)
	cfg.Features.CodeModeCoreTools = true
	cfg.codeModeBinaryPath = binPath
	env.setState(t, "claude", claudeDir, fakeMCPState{GetErr: "invalid config syntax"})
	env.setState(t, "codex", codexHome, fakeMCPState{Present: false})

	err := cfg.reconcileCodeModeMCP(t.Context())
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid config syntax")
	for _, c := range env.calls(t) {
		require.NotEqual(t, "add", c.Args[1])
		require.NotEqual(t, "remove", c.Args[1])
	}
}

func TestStartWithContextReconcilesOnlyWhenEnabled(t *testing.T) {
	env := newFakeMCPCLIEnv(t)
	_, codexHome, claudeDir := isolateHostEnv(t, env.binDir)
	binPath := fakeSuperagentBinary(t, "superagent")

	l1, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr1 := l1.Addr().String()
	require.NoError(t, l1.Close())

	l2, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr2 := l2.Addr().String()
	require.NoError(t, l2.Close())

	extToken := filepath.Join(t.TempDir(), "external.token")
	require.NoError(t, os.WriteFile(extToken, []byte("external-massd-token-at-least-32-bytes-long\n"), 0o600))

	cfg := testStoreConfig(t)
	cfg.Massd = &MassdConfig{Endpoint: "ws://127.0.0.1:1/jsonrpc", TokenFile: extToken}
	cfg.Listen = addr1
	cfg.codeModeBinaryPath = binPath
	cfg.Features.CodeModeCoreTools = false

	s1, err := StartWithContext(t.Context(), cfg, TelemetryOptions{})
	require.NoError(t, err)
	require.Empty(t, env.calls(t), "flag false must not invoke codex/claude MCP CLI")
	require.NoError(t, s1.Shutdown(t.Context()))

	// Now enable flag on a new port: StartWithContext writes mcp-bridge.json and reconciles both CLIs.
	cfg.Listen = addr2
	cfg.Features.CodeModeCoreTools = true
	s2, err := StartWithContext(t.Context(), cfg, TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, s2.Shutdown(ctx))
	})

	require.FileExists(t, cfg.MCPBridgeConfigPath())
	codexState := env.getState(t, "codex", codexHome)
	claudeState := env.getState(t, "claude", claudeDir)
	require.True(t, codexState.Present)
	require.True(t, claudeState.Present)
	require.Equal(t, []string{"mcp", "--bridge-file", cfg.MCPBridgeConfigPath()}, codexState.Args)
	require.Equal(t, []string{"mcp", "--bridge-file", cfg.MCPBridgeConfigPath()}, claudeState.Args)
}

func TestCodeModeReconcileSkipsMissingImplicitDefaultCLI(t *testing.T) {
	emptyDir := t.TempDir()
	isolateHostEnv(t, emptyDir)
	binPath := fakeSuperagentBinary(t, "superagent")

	cfg := testStoreConfig(t)
	cfg.Features.CodeModeCoreTools = true
	cfg.codeModeBinaryPath = binPath
	require.NoError(t, cfg.reconcileCodeModeMCP(t.Context()))
}

func TestCodeModeReconcileFailsMissingExplicitCLI(t *testing.T) {
	emptyDir := t.TempDir()
	isolateHostEnv(t, emptyDir)
	binPath := fakeSuperagentBinary(t, "superagent")

	cfg := testStoreConfig(t)
	cfg.Features.CodeModeCoreTools = true
	cfg.codeModeBinaryPath = binPath
	cfg.Runtimes = []massd.RuntimeDeclaration{
		{
			Name:   "codex",
			Type:   "codex",
			Config: map[string]any{},
		},
	}
	err := cfg.reconcileCodeModeMCP(t.Context())
	var problem *model.Error
	require.ErrorAs(t, err, &problem)
	require.Equal(t, "unavailable", problem.Code)
	require.Contains(t, err.Error(), fmt.Sprintf("runtime %q", "codex"))
}
