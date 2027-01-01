// Package claude orchestrates the Claude SDK provider behind MASS's Core lifecycle. Live event normalization is owned by agent/claude.
package claude

import (
	"context"
	"slices"

	"github.com/zoumo/agent-sdk-go/agent"
	agentclaude "github.com/zoumo/agent-sdk-go/agent/claude"
	nativeclaude "github.com/zoumo/agent-sdk-go/client/claude"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/massd/internal/configerr"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
)

type options = runtime.ProcessConfig

func parse(c runtime.Config) (options, error) {
	if _, connect := c["connect"]; connect {
		return options{}, configerr.Field("connect: claude does not support connect")
	}
	o, err := runtime.ParseProcessConfig(c)
	if err != nil {
		return o, err
	}
	if o.Listen != "" {
		return o, configerr.Field("launch.listen: claude does not support listen")
	}
	return o, nil
}

type Factory struct {
	TracerProvider trace.TracerProvider
	MeterProvider  metric.MeterProvider
}

type effortCatalogCore struct {
	*agentrelay.Core
	modelProbe      nativeclaude.Options
	importLaunchDir string
	importConfigDir string
	importHome      string
}

func (core *effortCatalogCore) ModelEffortUnsupported(ctx context.Context, model, effort string) bool {
	models, err := nativeclaude.ListModels(ctx, core.modelProbe)
	if err != nil {
		return false
	}
	found := false
	for _, entry := range models {
		if entry.Value != model {
			continue
		}
		if entry.SupportsEffort && (len(entry.SupportedEffortLevels) == 0 || slices.Contains(entry.SupportedEffortLevels, effort)) {
			return false
		}
		found = true
	}
	return found
}

func (Factory) ValidateInitialInput(input runtime.Input) error { return validateClaudeInput(input) }

func (Factory) Validate(c runtime.Config) error { _, err := parse(c); return err }

func (f Factory) New(_ string, c runtime.Config) (runtime.Core, error) {
	o, err := parse(c)
	if err != nil {
		return nil, err
	}
	o.Executable, err = o.ResolveExecutable("claude", agentclaude.Discover)
	if err != nil {
		return nil, err
	}
	environment, err := o.ResolveEnvironment()
	if err != nil {
		return nil, err
	}

	launchDir := o.Dir
	if launchDir != "" {
		launchDir, err = agentrelay.ResolveLocalCwd(launchDir)
		if err != nil {
			return nil, err
		}
	}
	args := slices.DeleteFunc(slices.Clone(o.Args), func(arg string) bool { return arg == "--replay-user-messages=false" })
	replayUserMessages := len(args) == len(o.Args)
	launch := &agentclaude.LaunchOptions{Executable: o.Executable, Args: args, Dir: launchDir, Env: o.LaunchEnvironment(environment, "claude")}
	provider := agentclaude.New(agentclaude.Config{
		Launch:                 launch,
		ReplayUserMessages:     replayUserMessages,
		DisableContextSampling: o.ContextSampling == runtime.ContextSamplingDisabled,
		TracerProvider:         f.TracerProvider,
		MeterProvider:          f.MeterProvider,
	})
	core := agentrelay.NewCore(provider, agentrelay.Options{
		Validate:       validateClaudeInput,
		LocalWorkspace: &agentrelay.LocalWorkspace{LaunchDir: o.Dir, PinnedLaunchDir: launchDir},
		Prepare: func(spec runtime.SessionSpec, options *agent.OpenOptions) error {
			config, err := claudeMCPServers(spec.MCPServers, environment)
			options.MCPServers = config.servers
			options.ProcessEnv = config.processEnv
			return err
		},
		Override: func(ctx context.Context, options agent.ResumeOptions) (agent.Session, error) {
			return provider.ResumeWithSystemPromptSnapshot(ctx, options, false)
		},
		KeepNativeRaw:  true,
		ClaudeReceipts: true,
	})
	configDir, _ := environment.LookupEnv("CLAUDE_CONFIG_DIR")
	home, _ := environment.LookupEnv("HOME")
	return &effortCatalogCore{Core: core, importLaunchDir: o.Dir, importConfigDir: configDir, importHome: home, modelProbe: nativeclaude.Options{
		CLIPath: launch.Executable, Args: launch.Args, WorkDir: launch.Dir, Env: launch.Env,
	}}, nil
}

func validateClaudeInput(input runtime.Input) error {
	if err := runtime.ValidateTextInput(input); err != nil {
		return err
	}
	if len(input.Content) != 1 {
		return &runtime.OperationError{
			Code:    "unsupported",
			Reason:  "multiple_content_blocks_unsupported",
			Message: "Claude text input supports exactly one content block",
		}
	}
	return nil
}
