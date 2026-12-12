// Package codex adapts the Codex agent provider to MASS runtime ownership.
package codex

import (
	"github.com/zoumo/agent-sdk-go/agent"
	agentcodex "github.com/zoumo/agent-sdk-go/agent/codex"
	"github.com/zoumo/agent-sdk-go/processenv"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/massd/pkg/events"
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
		o.Executable, err = o.ResolveExecutable("codex")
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
	return agentrelay.NewCore(provider, agentrelay.Options{
		SharedConnection: true, Validate: runtime.ValidateTextInput,
		Prepare: func(spec runtime.SessionSpec, options *agent.OpenOptions) error {
			servers, err := codexMCPServers(spec.MCPServers, environment)
			options.MCPServers = servers
			return err
		},
		EventSource: codexEventSource,
	}), nil
}

func codexEventSource(event events.SessionEvent) events.Source {
	codexMeta, _ := event.Meta["codex"].(map[string]any)
	turnID, _ := codexMeta["turnId"].(string)
	if turnID == "" {
		return event.Source()
	}
	// Only a root turn completion can settle the Prompt, even when a child shares its ID.
	_, child := codexMeta["sourceThreadId"]
	if _, state := event.Payload().(events.StateUpdate); state && !child && codexMeta["method"] == "turn/completed" {
		return event.Source().WithTerminalWork(turnID)
	}
	return event.Source().WithWork(turnID)
}
