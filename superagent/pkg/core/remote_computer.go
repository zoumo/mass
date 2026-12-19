package core

import (
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/zoumo/agent-sdk-go/mcp"

	"github.com/zoumo/mass/extensions/cua"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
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
			return nil, problem("invalid_argument", "configuration contains duplicate remoteComputer fields")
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
				return nil, problem("invalid_argument", field.prefix+field.name+" must be a nonempty string")
			}
			if field.name == "mode" && value != "static" {
				return nil, problem("invalid_argument", field.prefix+field.name+" must be static")
			}
			*field.target = value
		}
	}
	return result, nil
}

func cuaConfigFields(input any, path string, allowed ...string) (map[string]any, error) {
	fields, ok := input.(map[string]any)
	if !ok {
		return nil, problem("invalid_argument", path+" must be a mapping")
	}
	result := make(map[string]any, len(fields))
	for name, value := range fields {
		key := strings.ToLower(name)
		if _, exists := result[key]; exists {
			return nil, problem("invalid_argument", path+" contains a duplicate field")
		}
		if !slices.Contains(allowed, key) {
			if path == "remoteComputer.cua" && (key == "command" || key == "configfile") {
				return nil, problem("invalid_argument", path+" requires relayURL and static auth in place of command and configFile")
			}
			return nil, problem("invalid_argument", path+" contains an unknown field")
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
		return nil, problem("invalid_argument", "remoteComputer.cua.auth.mode must be static")
	}
	relay, err := cua.NewStaticRelay(cua.StaticRelayOptions{
		RelayURL: c.CUA.RelayURL, CAFile: c.CUA.CAFile,
		AdminTokenFile: c.CUA.Auth.AdminTokenFile, AccessTokenFile: c.CUA.Auth.AccessTokenFile,
	})
	if err != nil {
		return nil, problem("invalid_argument", fmt.Sprintf("remoteComputer.cua.%s", err))
	}
	return relay, nil
}

const (
	cuaMCPName = "cua-mcp"

	remoteComputerConfigurationChanged = "remote_computer_configuration_changed"
)

func cuaRole(role string) bool { return role == "issue" || role == "ticket" }

func (c Config) managedMCPServers(b SessionBinding) ([]runtime.MCPServer, error) {
	endpoint, ok := roleMCPFor(b.Role)
	if !ok {
		return nil, problem("invalid_argument", "unknown SessionBinding role")
	}
	origin, err := c.mcpOrigin()
	if err != nil {
		return nil, err
	}
	headers := []mcp.NamedValue{{Name: "Authorization", ValueFrom: &mcp.ValueSource{
		FileKeyRef: &mcp.FileKeyRef{Path: filepath.Join(c.DataDir, mcpCredentialsDir, b.capabilityFileID()+".env"), Key: "AUTHORIZATION"},
	}}}
	servers := []runtime.MCPServer{{Name: endpoint.name, Type: runtime.MCPTransportHTTP, URL: origin + endpoint.path, Headers: headers}}
	if c.RemoteComputer != nil && cuaRole(b.Role) {
		cuaEndpoint := origin + cuaMCPPath
		servers = append(servers, runtime.MCPServer{Name: cuaMCPName, Type: runtime.MCPTransportHTTP, URL: cuaEndpoint, Headers: headers})
	}
	return servers, nil
}

func isManagedMCPServer(server runtime.MCPServer) bool {
	return server.Name == cuaMCPName || slices.ContainsFunc(roleMCPs[:], func(endpoint roleMCP) bool {
		return server.Name == endpoint.name
	})
}

func (c Config) applySessionTools(b SessionBinding, spec *resource.SessionSpec) error {
	managed, err := c.managedMCPServers(b)
	if err != nil {
		return err
	}
	if spec.MCPServers != nil {
		managed = append(slices.DeleteFunc(slices.Clone(*spec.MCPServers), isManagedMCPServer), managed...)
	}
	spec.MCPServers = &managed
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

func (c Config) matchesSessionTools(b SessionBinding, spec resource.SessionSpec) bool {
	restrictLocal := spec.Tools != nil && spec.Tools.RestrictLocal != nil && *spec.Tools.RestrictLocal
	if restrictLocal != (c.RemoteComputer != nil) || spec.MCPServers == nil {
		return false
	}
	expected, err := c.managedMCPServers(b)
	if err != nil {
		return false
	}
	actual := slices.DeleteFunc(slices.Clone(*spec.MCPServers), func(server runtime.MCPServer) bool {
		return !isManagedMCPServer(server)
	})
	return slices.EqualFunc(actual, expected, func(a, b runtime.MCPServer) bool {
		return reflect.DeepEqual(a, b)
	})
}
