package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type workspace struct {
	daemonDir   string
	workDir     string
	tracker     string
	launcher    string
	environment []string
}

func prepareWorkspace(root string, opts options) (workspace, error) {
	layout := workspace{
		daemonDir: filepath.Join(root, "daemon"),
		workDir:   filepath.Join(root, "work"),
		tracker:   filepath.Join(root, "native"),
		launcher:  filepath.Join(root, opts.provider),
	}
	home := filepath.Join(root, "home")
	tmp := filepath.Join(root, "tmp")
	agentConfig := filepath.Join(root, "config")
	for _, dir := range []string{layout.daemonDir, layout.workDir, layout.tracker, home, tmp, agentConfig} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			return layout, err
		}
	}
	layout.environment = []string{
		"HOME=" + home, "TMPDIR=" + tmp,
		"XDG_CONFIG_HOME=" + filepath.Join(root, "xdg-config"),
		"XDG_DATA_HOME=" + filepath.Join(root, "xdg-data"),
		"XDG_CACHE_HOME=" + filepath.Join(root, "xdg-cache"),
		"MASS_SMOKE_CLI=" + opts.cli, "MASS_SMOKE_TRACKER=" + layout.tracker,
	}
	for _, name := range []string{"PATH", "HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if value, ok := os.LookupEnv(name); ok {
			layout.environment = append(layout.environment, name+"="+value)
		}
	}
	if opts.provider == "codex" {
		layout.environment = append(layout.environment, "CODEX_HOME="+agentConfig)
		config := []byte("cli_auth_credentials_store = \"file\"\nproject_root_markers = []\nproject_doc_max_bytes = 0\n")
		if err := os.WriteFile(filepath.Join(agentConfig, "config.toml"), config, 0o600); err != nil {
			return layout, err
		}
	} else {
		layout.environment = append(layout.environment, "CLAUDE_CONFIG_DIR="+agentConfig)
	}
	// Claude's SDK starts its CLI in a separate process group. Record the
	// native launch group before replacing this process with the supplied CLI.
	const script = `#!/bin/sh
set -eu
group=$(ps -o pgid= -p "$$")
test -n "$group"
printf '%s\n' "$group" > "$MASS_SMOKE_TRACKER/$$"
exec "$MASS_SMOKE_CLI" "$@"
`
	return layout, os.WriteFile(layout.launcher, []byte(script), 0o700)
}

type authentication struct {
	method string
	name   string
	value  string
}

func selectAuth(provider string, controlled bool) authentication {
	if controlled {
		return authentication{method: "controlled_peer"}
	}
	names := []string{"OPENAI_API_KEY", "CODEX_ACCESS_TOKEN"}
	if provider == "claude" {
		names = []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"}
	}
	for _, name := range names {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			return authentication{method: strings.ToLower(name), name: name, value: value}
		}
	}
	return authentication{}
}

func (a authentication) configure(ctx context.Context, opts options, layout *workspace) error {
	if a.name == "" {
		return nil
	}
	if opts.provider == "claude" {
		layout.environment = append(layout.environment, a.name+"="+a.value)
		return nil
	}
	flag := "--with-api-key"
	if a.name == "CODEX_ACCESS_TOKEN" {
		flag = "--with-access-token"
	}
	command, cancel := nativeCommand(ctx, opts, *layout, "login", flag)
	defer cancel()
	command.Stdin = strings.NewReader(a.value + "\n")
	// Codex stores auth in the private CODEX_HOME. Neither command output,
	// argument vectors, runtime resources, nor evidence carry the credential.
	return command.Run()
}

var versions = map[string]*regexp.Regexp{
	"codex":  regexp.MustCompile(`^codex-cli [0-9]+\.[0-9]+\.[0-9]+[A-Za-z0-9.+-]*$`),
	"claude": regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+[A-Za-z0-9.+-]* \(Claude Code\)$`),
}

func readVersion(ctx context.Context, opts options, layout workspace) (string, error) {
	command, cancel := nativeCommand(ctx, opts, layout, "--version")
	defer cancel()
	output, err := command.Output()
	if err != nil {
		return "", err
	}
	version := strings.TrimSpace(string(output))
	if !versions[opts.provider].MatchString(version) {
		return "", errors.New("unrecognized CLI version")
	}
	return version, nil
}

func nativeCommand(ctx context.Context, opts options, layout workspace, args ...string) (*exec.Cmd, context.CancelFunc) {
	stageCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	command := exec.CommandContext(stageCtx, opts.cli, args...)
	command.Dir, command.Env = layout.workDir, layout.environment
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.WaitDelay = time.Second
	command.Cancel = func() error { return syscall.Kill(-command.Process.Pid, syscall.SIGKILL) }
	return command, cancel
}

func nativeProcessesGone(path string) (int, bool) {
	pidFiles, err := os.ReadDir(path)
	if err != nil {
		return 0, false
	}
	processes := map[int]struct{}{}
	for _, file := range pidFiles {
		pid, pidErr := strconv.Atoi(file.Name())
		contents, readErr := os.ReadFile(filepath.Join(path, file.Name()))
		group, groupErr := strconv.Atoi(strings.TrimSpace(string(contents)))
		if pidErr != nil || readErr != nil || groupErr != nil || pid <= 1 || group <= 1 {
			return len(pidFiles), false
		}
		processes[pid] = struct{}{}
		processes[-group] = struct{}{}
	}
	deadline := time.Now().Add(time.Second)
	for len(processes) > 0 {
		for process := range processes {
			if errors.Is(syscall.Kill(process, 0), syscall.ESRCH) {
				delete(processes, process)
			}
		}
		if len(processes) > 0 {
			if time.Now().After(deadline) {
				return len(pidFiles), false
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	return len(pidFiles), true
}
