package dws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/zoumo/mass/superagent/core/pkg/triggeridentity"
	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
	"github.com/zoumo/mass/superagent/triggers/internal/trigger"
	"github.com/zoumo/mass/superagent/triggers/internal/triggerdb"
	"github.com/zoumo/mass/superagent/triggers/pkg/managed"
)

type Component struct {
	config  dwsConfig
	control *managed.Control
}

// Descriptor contains the configuration bindings Compose uses to isolate the
// DWS child process. It contains no credential values.
type Descriptor struct {
	Source                         string
	CoreTokenEnv, UpstreamTokenEnv string
	StatusListen, DatabasePath     string
	UpstreamTokenFile              string
	FeedbackPath                   string
}

func Load(path string, section io.Reader, coreEndpoint string) (Component, error) {
	c, err := loadDWSConfig(path, section, coreEndpoint)
	return Component{config: c}, err
}

func LoadSupervised(path string, section io.Reader, coreEndpoint, databasePath string, control *managed.Control) (Component, error) {
	component, err := Load(path, section, coreEndpoint)
	component.config.DatabasePath = databasePath
	component.control = control
	return component, err
}

func (c Component) Describe() Descriptor {
	d := c.config
	return Descriptor{
		Source:       d.Source,
		CoreTokenEnv: coreTokenEnv, StatusListen: d.Listen, DatabasePath: d.DatabasePath,
		FeedbackPath: d.feedbackPath(),
	}
}

func (c Component) Check(ctx context.Context, out io.Writer) error {
	d, _, version, err := c.preflight(ctx)
	if err != nil {
		return err
	}
	paths := c.Describe()
	if err := triggerdb.CheckDestination(ctx, paths.DatabasePath, dwsDatabaseIdentity(d)); err != nil {
		return err
	}
	info, err := os.Stat(paths.FeedbackPath)
	if !errors.Is(err, os.ErrNotExist) && (err != nil || !info.Mode().IsRegular()) {
		return errors.New("DWS feedback state path must be a regular file")
	}
	return json.NewEncoder(out).Encode(map[string]any{
		"status": "contract_checked", "version": version, "profileExplicit": c.config.Profile != "", "liveSubscriptionStarted": false,
	})
}

func (c Component) Serve(ctx context.Context, out io.Writer) error {
	d, core, _, err := c.preflight(ctx)
	if err != nil {
		return err
	}
	return run(ctx, d, core, out, c.control)
}

func (c Component) preflight(ctx context.Context) (dwsConfig, *coreclient.Client, string, error) {
	d := c.config
	if err := trigger.ValidateCoreEndpoint(d.CoreEndpoint); err != nil {
		return d, nil, "", fmt.Errorf("%s: %w", coreEndpointEnv, err)
	}
	token := os.Getenv(coreTokenEnv)
	if !triggeridentity.ValidToken(token) {
		return d, nil, "", errors.New("the Core credential reference must resolve to at least 32 non-whitespace bytes")
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	if err := d.resolveIdentity(ctx); err != nil {
		return d, nil, "", err
	}
	version, err := preflight(ctx, d)
	if err != nil {
		return d, nil, "", err
	}
	core, err := coreclient.New(d.CoreEndpoint, time.Duration(d.RequestMillis)*time.Millisecond, token, d.Source, d.AccountID)
	return d, core, version, err
}
