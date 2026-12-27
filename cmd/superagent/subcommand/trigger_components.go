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

func loadStandaloneTrigger(kind, path string) (triggerComponent, error) {
	switch kind {
	case triggerDWS:
		return dws.Load(path)
	case triggerGitHub:
		return github.Load(path)
	default:
		return nil, errors.New("unknown Trigger")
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
