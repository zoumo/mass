// Package codex adapts the Codex agent provider to MASS runtime ownership.
package codex

import (
	"github.com/zoumo/agent-sdk-go/agent"
	agentcodex "github.com/zoumo/agent-sdk-go/agent/codex"
	"github.com/zoumo/agent-sdk-go/processenv"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
)

type options struct {
	runtime.ProcessConfig
	connect *agentcodex.ConnectOptions
}

type Factory struct {
	TracerProvider trace.TracerProvider
	MeterProvider  metric.MeterProvider
}

func (Factory) ValidateInitialInput(input runtime.Input) error {
	return runtime.ValidateTextInput(input)
}

func (Factory) Validate(c runtime.Config) error { _, err := parse(c); return err }

func (f Factory) New(_ string, c runtime.Config) (runtime.Core, error) {
	o, err := parse(c)
	if err != nil {
		return nil, err
	}
	config := agentcodex.Config{
		TracerProvider: f.TracerProvider,
		MeterProvider:  f.MeterProvider,
		Connect:        o.connect,
	}
	config.Initialize.ClientInfo.Name = "mass"
	config.Initialize.ClientInfo.Version = "2"
	var environment processenv.Snapshot
	if o.connect == nil {
		o.Executable, err = o.ResolveExecutable("codex", agentcodex.Discover)
		if err != nil {
			return nil, err
		}
		environment, err = o.ResolveEnvironment()
		if err != nil {
			return nil, err
		}
		config.Launch = &agentcodex.LaunchOptions{
			Executable: o.Executable,
			Args:       o.Args,
			Dir:        o.Dir,
			Listen:     o.Listen,
			Env:        o.LaunchEnvironment(environment, "codex"),
		}
	}
	provider := agentcodex.New(config)
	relay := agentrelay.Options{
		SharedConnection: true, Validate: runtime.ValidateTextInput,
		Prepare: func(spec runtime.SessionSpec, options *agent.OpenOptions) error {
			servers, err := codexMCPServers(spec.MCPServers, environment)
			options.MCPServers = servers
			return err
		},
	}
	if o.connect == nil {
		relay.LocalWorkspace = &agentrelay.LocalWorkspace{NormalizeLegacyResume: true}
		relay.PrepareAttachment = localAttachment(provider)
	}
	return &importCore{Core: agentrelay.NewCore(provider, relay), provider: provider, local: o.connect == nil}, nil
}
