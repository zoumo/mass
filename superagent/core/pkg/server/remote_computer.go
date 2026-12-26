package server

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/zoumo/agent-sdk-go/mcp"

	"github.com/zoumo/mass/extensions/cua"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	mcppkg "github.com/zoumo/mass/superagent/core/pkg/mcp"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

type RemoteComputerConfig struct {
	CUA CUAConfig
}

type CUAConfig struct {
	RelayURL string
	CAFile   string
	Auth     CUAAuthConfig
}

type CUAAuthConfig struct {
	Mode            string
	AdminTokenFile  string
	AccessTokenFile string
}

func decodeRemoteComputer(fields map[string]any) (*RemoteComputerConfig, error) {
	var result *RemoteComputerConfig
	for name, input := range fields {
		if !strings.EqualFold(name, "remoteComputer") {
			continue
		}
		if result != nil {
			return nil, model.Problem("invalid_argument", "configuration contains duplicate remoteComputer fields")
		}
		delete(fields, name)
		computer, err := cuaConfigFields(input, "remoteComputer", "cua")
		if err != nil {
			return nil, err
		}
		config, err := cuaConfigFields(computer["cua"], "remoteComputer.cua", "relayurl", "cafile", "auth")
		if err != nil {
			return nil, err
		}
		auth, err := cuaConfigFields(config["auth"], "remoteComputer.cua.auth", "mode", "admintokenfile", "accesstokenfile")
		if err != nil {
			return nil, err
		}
		result = new(RemoteComputerConfig)
		for _, field := range []struct {
			fields   map[string]any
			prefix   string
			name     string
			target   *string
			optional bool
		}{
			{config, "remoteComputer.cua.", "relayURL", &result.CUA.RelayURL, false},
			{config, "remoteComputer.cua.", "caFile", &result.CUA.CAFile, true},
			{auth, "remoteComputer.cua.auth.", "mode", &result.CUA.Auth.Mode, false},
			{auth, "remoteComputer.cua.auth.", "adminTokenFile", &result.CUA.Auth.AdminTokenFile, false},
			{auth, "remoteComputer.cua.auth.", "accessTokenFile", &result.CUA.Auth.AccessTokenFile, false},
		} {
			raw, exists := field.fields[strings.ToLower(field.name)]
			if !exists && field.optional {
				continue
			}
			value, ok := raw.(string)
			if !ok || strings.TrimSpace(value) == "" || strings.ContainsRune(value, 0) {
				return nil, model.Problem("invalid_argument", field.prefix+field.name+" must be a nonempty string")
			}
			if field.name == "mode" && value != "static" {
				return nil, model.Problem("invalid_argument", field.prefix+field.name+" must be static")
			}
			*field.target = value
		}
	}
	return result, nil
}

func cuaConfigFields(input any, path string, allowed ...string) (map[string]any, error) {
	fields, ok := input.(map[string]any)
	if !ok {
		return nil, model.Problem("invalid_argument", path+" must be a mapping")
	}
	result := make(map[string]any, len(fields))
	for name, value := range fields {
		key := strings.ToLower(name)
		if _, exists := result[key]; exists {
			return nil, model.Problem("invalid_argument", path+" contains a duplicate field")
		}
		if !slices.Contains(allowed, key) {
			if path == "remoteComputer.cua" && (key == "command" || key == "configfile") {
				return nil, model.Problem("invalid_argument", path+" requires relayURL and static auth in place of command and configFile")
			}
			return nil, model.Problem("invalid_argument", path+" contains an unknown field")
		}
		result[key] = value
	}
	return result, nil
}

func (c *RemoteComputerConfig) resolvePaths(resolve func(string) string) error {
	c.CUA.CAFile = resolve(c.CUA.CAFile)
	c.CUA.Auth.AdminTokenFile = resolve(c.CUA.Auth.AdminTokenFile)
	c.CUA.Auth.AccessTokenFile = resolve(c.CUA.Auth.AccessTokenFile)
	_, err := c.openRelay()
	return err
}

func (c *RemoteComputerConfig) openRelay() (*cua.StaticRelay, error) {
	if c.CUA.Auth.Mode != "static" {
		return nil, model.Problem("invalid_argument", "remoteComputer.cua.auth.mode must be static")
	}
	relay, err := cua.NewStaticRelay(cua.StaticRelayOptions{
		RelayURL: c.CUA.RelayURL, CAFile: c.CUA.CAFile,
		AdminTokenFile: c.CUA.Auth.AdminTokenFile, AccessTokenFile: c.CUA.Auth.AccessTokenFile,
	})
	if err != nil {
		return nil, model.Problem("invalid_argument", fmt.Sprintf("remoteComputer.cua.%s", err))
	}
	return relay, nil
}

const (
	cuaMCPName = "cua-mcp"

	remoteComputerConfigurationChanged = "remote_computer_configuration_changed"
	codeModeConfigurationChanged       = "code_mode_configuration_changed"

	codeModePromptHeading = "Core Role Tools (Code Mode)"
	codeModePromptBody    = codeModePromptHeading + "\n" +
		"Role tools described in this prompt are exposed through the global `" + mcppkg.BridgeServerName + "` MCP server instead of dedicated per-role HTTP MCP servers. " +
		"Do not look for `superagent-router`, `superagent-issue`, or `superagent-ticket` MCP servers. " +
		"Use `" + mcppkg.BridgeServerName + "` tools:\n" +
		"- `search_tools`: discover available role tools by optional `keyword` (omit `keyword` to list all role tools).\n" +
		"- `describe`: inspect the full description and JSON `inputSchema` for one or more tools via `tools: [...]`.\n" +
		"- `execute`: invoke a role tool with `{ tool: \"<name>\", arguments: { ... } }`."
	codeModePromptSection = "\n\n" + codeModePromptBody
)

func cuaRole(role string) bool { return role == "issue" || role == "ticket" }

func hasCodeModePrompt(prompt string) bool {
	return prompt == codeModePromptBody || strings.HasSuffix(prompt, codeModePromptSection)
}

func stripCodeModePrompt(prompt string) string {
	if trimmed, ok := strings.CutSuffix(prompt, codeModePromptSection); ok {
		return trimmed
	}
	if prompt == codeModePromptBody {
		return ""
	}
	return prompt
}

func applyCodeModePrompt(prompt string, enabled bool) string {
	base := stripCodeModePrompt(prompt)
	if !enabled {
		return base
	}
	if base == "" {
		return codeModePromptBody
	}
	return base + codeModePromptSection
}

func (c Config) managedMCPServers(b sessionpkg.SessionBinding) ([]runtime.MCPServer, error) {
	endpoint, ok := roleMCPFor(b.Role)
	if !ok {
		return nil, model.Problem("invalid_argument", "unknown sessionpkg.SessionBinding role")
	}
	origin, err := c.mcpOrigin()
	if err != nil {
		return nil, err
	}
	headers := []mcp.NamedValue{{Name: "Authorization", ValueFrom: &mcp.ValueSource{
		FileKeyRef: &mcp.FileKeyRef{Path: c.credentialPath(b), Key: "AUTHORIZATION"},
	}}}
	servers := []runtime.MCPServer{}
	if !c.Features.CodeModeCoreTools {
		servers = append(servers, runtime.MCPServer{Name: endpoint.name, Type: runtime.MCPTransportHTTP, URL: origin + endpoint.path, Headers: headers})
	}
	if c.RemoteComputer != nil && cuaRole(b.Role) {
		cuaEndpoint := origin + mcppkg.CUAPath
		servers = append(servers, runtime.MCPServer{Name: cuaMCPName, Type: runtime.MCPTransportHTTP, URL: cuaEndpoint, Headers: headers})
	}
	return servers, nil
}

func (c Config) applySessionTools(b sessionpkg.SessionBinding, spec *resource.SessionSpec) error {
	managed, err := c.managedMCPServers(b)
	if err != nil {
		return err
	}
	// Core owns the creation request. MASS merges Runtime defaults separately.
	spec.MCPServers = &managed
	spec.SystemPrompt = applyCodeModePrompt(spec.SystemPrompt, c.Features.CodeModeCoreTools)
	if spec.Tools != nil || c.RemoteComputer != nil {
		tools := runtime.CloneToolOptions(spec.Tools)
		if tools == nil {
			tools = new(runtime.ToolOptions)
		}
		tools.RestrictLocal = nil
		if c.RemoteComputer != nil {
			tools.RestrictLocal = new(true)
		}
		spec.Tools = tools
	}
	return nil
}

func (c Config) matchesSessionTools(b sessionpkg.SessionBinding, spec resource.SessionSpec) bool {
	restrictLocal := spec.Tools != nil && spec.Tools.RestrictLocal != nil && *spec.Tools.RestrictLocal
	if restrictLocal != (c.RemoteComputer != nil) {
		return false
	}
	if hasCodeModePrompt(spec.SystemPrompt) != c.Features.CodeModeCoreTools {
		return false
	}
	expected, err := c.managedMCPServers(b)
	if err != nil {
		return false
	}
	if len(expected) == 0 {
		return spec.MCPServers == nil || len(*spec.MCPServers) == 0
	}
	return spec.MCPServers != nil && reflect.DeepEqual(*spec.MCPServers, expected)
}

func (c Config) sessionToolsMismatchReason(b sessionpkg.SessionBinding, spec resource.SessionSpec) string {
	if c.codeModeConfigurationDiffers(b, spec) {
		return codeModeConfigurationChanged
	}
	return remoteComputerConfigurationChanged
}

func (c Config) codeModeConfigurationDiffers(b sessionpkg.SessionBinding, spec resource.SessionSpec) bool {
	if hasCodeModePrompt(spec.SystemPrompt) != c.Features.CodeModeCoreTools {
		return true
	}
	endpoint, ok := roleMCPFor(b.Role)
	if !ok {
		return false
	}
	hasRoleMCP := false
	if spec.MCPServers != nil {
		for _, srv := range *spec.MCPServers {
			if srv.Name == endpoint.name {
				hasRoleMCP = true
				break
			}
		}
	}
	return hasRoleMCP == c.Features.CodeModeCoreTools
}
