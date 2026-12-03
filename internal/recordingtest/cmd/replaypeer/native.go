package main

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"syscall"
)

// launchNative preserves the selected public settings in consumer evidence.
// Replay omits local launcher arguments because they may contain credentials.
func launchNative(args []string) error {
	if len(args) < 2 {
		return errors.New("expected native launch evidence path and executable")
	}
	evidence := map[string]string{}
	for i, arg := range args[2:] {
		name, value, assigned := strings.Cut(arg, "=")
		switch name {
		case "--model", "--effort", "--append-system-prompt", "--system-prompt-snapshot", "--resume", "--mcp-config":
			if !assigned && i+3 < len(args) {
				value = args[i+3]
			}
			if name != "--mcp-config" {
				evidence[name] = value
				continue
			}
			var config struct {
				Servers map[string]struct {
					Type    string `json:"type"`
					URL     string `json:"url"`
					Command string `json:"command"`
				} `json:"mcpServers"`
			}
			if err := json.Unmarshal([]byte(value), &config); err != nil {
				return errors.New("invalid native MCP configuration")
			}
			if server, ok := config.Servers["mass-admission"]; ok {
				evidence["mcp.type"] = server.Type
				evidence["mcp.url"] = server.URL
				evidence["mcp.command"] = server.Command
			}
		}
	}
	file, err := os.OpenFile(args[0], os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := errors.Join(json.NewEncoder(file).Encode(evidence), file.Close()); err != nil {
		return err
	}
	return syscall.Exec(args[1], args[1:], os.Environ())
}
