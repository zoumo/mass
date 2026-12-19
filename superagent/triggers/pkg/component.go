package triggers

import (
	"context"
	"errors"
	"io"
	"path/filepath"

	"github.com/zoumo/mass/superagent/triggers/pkg/dws"
	"github.com/zoumo/mass/superagent/triggers/pkg/github"
	"github.com/zoumo/mass/superagent/triggers/internal/trigger"
)

const (
	DWS    = "dws"
	GitHub = "github"
)

// Descriptor exposes the configuration Compose needs to check bindings and
// isolate environment variables. It contains credential names only.
type Descriptor = trigger.Descriptor

type adapter interface {
	Describe() Descriptor
	Check(context.Context, io.Writer) error
	Serve(context.Context, io.Writer) error
}

// Component holds a validated Trigger configuration without reading credentials
// or contacting an upstream service.
type Component struct{ adapter adapter }

// Load reads a standalone configuration file, or a Compose section with a
// supervisor-supplied Core endpoint. Relative paths in a section use path's
// directory as their base. Standalone configurations use absolute paths.
func Load(kind, path string, section io.Reader, coreEndpoint string) (Component, error) {
	var err error
	if section != nil {
		path, err = filepath.Abs(path)
		if err != nil {
			return Component{}, errors.New("cannot resolve configuration path")
		}
	}
	switch kind {
	case DWS:
		c, err := dws.Load(path, section, coreEndpoint)
		return Component{adapter: c}, err
	case GitHub:
		c, err := github.Load(path, section, coreEndpoint)
		return Component{adapter: c}, err
	default:
		return Component{}, errors.New("unknown Trigger")
	}
}

func (c Component) selected() adapter {
	if c.adapter == nil {
		return dws.Component{}
	}
	return c.adapter
}

func (c Component) Describe() Descriptor { return c.selected().Describe() }

// ResolveUpstreamToken reads the GitHub credential. DWS manages its own login.
func (c Component) ResolveUpstreamToken(ctx context.Context) (string, error) {
	if adapter, ok := c.adapter.(github.Component); ok {
		return adapter.ResolveUpstreamToken(ctx)
	}
	return "", nil
}

// WithUpstreamToken binds the GitHub credential already resolved by Compose.
func (c Component) WithUpstreamToken(token string) Component {
	if adapter, ok := c.adapter.(github.Component); ok {
		c.adapter = adapter.WithUpstreamToken(token)
	}
	return c
}

// Check verifies the configured credentials, state paths and local command contract.
// State ownership and exclusive lock acquisition are checked when Serve opens the state.
func (c Component) Check(ctx context.Context, out io.Writer) error {
	return c.selected().Check(ctx, out)
}

func (c Component) Serve(ctx context.Context, out io.Writer) error {
	return c.selected().Serve(ctx, out)
}

// Status reads the selected Trigger's local status endpoint.
func Status(ctx context.Context, kind, endpoint string, out io.Writer) error {
	if kind == GitHub {
		return github.Status(ctx, endpoint, out)
	}
	return dws.Status(ctx, endpoint, out)
}
