package runtime

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/zoumo/agent-sdk-go/agent"
	"github.com/zoumo/agent-sdk-go/processenv"

	"github.com/zoumo/mass/massd/internal/configerr"
)

const ContextSamplingDisabled = "disabled"

// ProcessConfig fixes launch inputs without reading provider credentials or data.
type ProcessConfig struct {
	Executable string
	Dir        string
	Listen     string
	Scenario   string
	Args       []string
	// ContextSampling disables proactive context reads for strict Replay
	// fixtures. It never changes native push handling.
	ContextSampling string

	environment processenv.Declaration
}

func ParseProcessConfig(input Config) (ProcessConfig, error) {
	var o ProcessConfig
	if len(input) == 0 {
		return o, nil
	}
	config, ok := input["launch"].(map[string]any)
	if !ok || config == nil || len(input) != 1 {
		return o, configerr.Field("launch: expected a single launch object")
	}
	for key, value := range config {
		switch key {
		case "executable", "scenario", "contextSampling", "dir", "listen":
			s, ok := value.(string)
			if !ok {
				return o, configerr.Field("launch." + key + ": must be a string")
			}
			switch key {
			case "dir":
				if !filepath.IsAbs(s) || strings.ContainsRune(s, 0) {
					return o, configerr.Field("launch.dir: absolute launch directory required")
				}
				o.Dir = s
			case "listen":
				if s == "" {
					return o, configerr.Field("launch.listen: listen address required")
				}
				o.Listen = s
			case "executable":
				o.Executable = s
			case "scenario":
				o.Scenario = s
			case "contextSampling":
				o.ContextSampling = s
			}
		case "args":
			switch args := value.(type) {
			case []string:
				o.Args = append([]string{}, args...)
			case []any:
				o.Args = []string{}
				for _, arg := range args {
					s, ok := arg.(string)
					if !ok {
						return o, configerr.Field("launch.args: must contain strings")
					}
					o.Args = append(o.Args, s)
				}
			default:
				return o, configerr.Field("launch.args: must be an array of strings")
			}
		case "env":
			entries, err := decodeProcessEnvList[processenv.NamedValue](key, value)
			if err != nil {
				return o, configerr.Field("launch.env: expected an array of valid environment entries")
			}
			o.environment.Env = entries
		case "envFrom":
			sources, err := decodeProcessEnvList[processenv.ImportSource](key, value)
			if err != nil {
				return o, configerr.Field("launch.envFrom: expected an array of valid environment sources")
			}
			o.environment.EnvFrom = sources
		default:
			return o, fmt.Errorf("unknown process config %q", key)
		}
	}
	if _, explicit := config["executable"]; explicit && (!filepath.IsAbs(o.Executable) || strings.ContainsRune(o.Executable, 0)) {
		return o, configerr.Field("launch.executable: explicit absolute executable required")
	}
	if o.Scenario != "" && (!filepath.IsAbs(o.Scenario) || strings.ContainsRune(o.Scenario, 0)) {
		return o, configerr.Field("launch.scenario: synthetic scenario must be absolute")
	}
	if o.ContextSampling != "" && o.ContextSampling != ContextSamplingDisabled {
		return o, configerr.Field("launch.contextSampling: must be disabled when set")
	}
	for _, arg := range o.Args {
		if strings.ContainsRune(arg, 0) {
			return o, configerr.Field("launch.args: invalid process argument")
		}
	}
	if err := o.environment.Validate(); err != nil {
		return o, err
	}
	return o, nil
}

func (o ProcessConfig) ResolveExecutable(command string, discover func(context.Context, agent.DiscoverOptions) (agent.Installation, error)) (string, error) {
	if o.Executable != "" {
		return o.Executable, nil
	}
	installation, err := discover(context.Background(), agent.DiscoverOptions{PathOnly: true})
	if err != nil {
		return "", errors.Join(ErrResourcesReleased, &OperationError{
			Code:    "unavailable",
			Reason:  "agent_executable_unavailable",
			Message: fmt.Sprintf("No trusted %q executable was found on the daemon's PATH; install it or configure an absolute launch executable", command),
		})
	}
	return installation.Executable, nil
}

// LaunchEnvironment adds the synthetic peer selector to the SDK snapshot.
func (o ProcessConfig) LaunchEnvironment(snapshot processenv.Snapshot, provider string) processenv.Declaration {
	env := snapshot.Declaration()
	if o.Scenario != "" {
		env = env.WithOverrides(strings.ToUpper(provider) + "_MOCK_SCENARIO=" + o.Scenario)
	}
	return env
}
