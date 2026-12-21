package subcommand

import (
	"context"
	"errors"
	"io"

	"github.com/zoumo/mass/superagent/triggers/pkg/dws"
	"github.com/zoumo/mass/superagent/triggers/pkg/github"
)

const (
	triggerDWS    = "dws"
	triggerGitHub = "github"
)

type triggerComponent interface {
	Check(context.Context, io.Writer) error
	Serve(context.Context, io.Writer) error
}

type triggerDescriptor struct {
	Source                         string
	CoreTokenEnv, UpstreamTokenEnv string
	StatusListen, DatabasePath     string
	UpstreamTokenFile              string
	FeedbackPath                   string
}

func loadTrigger(kind, path string, section io.Reader, coreEndpoint string) (triggerComponent, triggerDescriptor, error) {
	switch kind {
	case triggerDWS:
		component, err := dws.Load(path, section, coreEndpoint)
		if err != nil {
			return nil, triggerDescriptor{}, err
		}
		descriptor := component.Describe()
		return component, triggerDescriptor{
			Source: descriptor.Source, CoreTokenEnv: descriptor.CoreTokenEnv,
			StatusListen: descriptor.StatusListen, DatabasePath: descriptor.DatabasePath,
			FeedbackPath: descriptor.FeedbackPath,
		}, nil
	case triggerGitHub:
		component, err := github.Load(path, section, coreEndpoint)
		if err != nil {
			return nil, triggerDescriptor{}, err
		}
		descriptor := component.Describe()
		return component, triggerDescriptor{
			Source: descriptor.Source, CoreTokenEnv: descriptor.CoreTokenEnv,
			UpstreamTokenEnv: descriptor.UpstreamTokenEnv, StatusListen: descriptor.StatusListen,
			DatabasePath: descriptor.DatabasePath, UpstreamTokenFile: descriptor.UpstreamTokenFile,
		}, nil
	default:
		return nil, triggerDescriptor{}, errors.New("unknown Trigger")
	}
}

func triggerStatus(ctx context.Context, kind, endpoint string, out io.Writer) error {
	switch kind {
	case triggerDWS:
		return dws.Status(ctx, endpoint, out)
	case triggerGitHub:
		return github.Status(ctx, endpoint, out)
	default:
		return errors.New("unknown Trigger")
	}
}

func bindTriggerToken(component triggerComponent, token string) triggerComponent {
	if githubComponent, ok := component.(github.Component); ok {
		return githubComponent.WithUpstreamToken(token)
	}
	return component
}
