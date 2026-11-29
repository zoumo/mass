package dws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/zoumo/mass/superagent/internal/triggeridentity"
	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
	"github.com/zoumo/mass/superagent/triggers/internal/trigger"
	"github.com/zoumo/mass/superagent/triggers/internal/triggerdb"
)

type Component struct{ config dwsConfig }

func Load(path string, section io.Reader, coreEndpoint string) (Component, error) {
	c, err := loadDWSConfig(path, section, coreEndpoint)
	return Component{config: c}, err
}

func (c Component) Describe() trigger.Descriptor {
	d := c.config
	paths := trigger.Descriptor{
		Source:       d.Source,
		CoreTokenEnv: coreTokenEnv, StatusListen: d.Listen, DatabasePath: d.DatabasePath,
	}
	if d.Feedback != nil {
		paths.FeedbackPath = d.Feedback.StatePath
	}
	return paths
}

func (c Component) Check(ctx context.Context, out io.Writer) error {
	d, _, version, err := c.preflight(ctx)
	if err != nil {
		return err
	}
	paths := c.Describe()
	if err := triggerdb.CheckDestination(paths.DatabasePath, dwsDatabaseIdentity(d)); err != nil {
		return err
	}
	if paths.FeedbackPath != "" {
		if err := triggerdb.CheckParent(paths.FeedbackPath); err != nil {
			return fmt.Errorf("feedback.statePath: %w", err)
		}
		info, err := os.Stat(paths.FeedbackPath)
		if !errors.Is(err, os.ErrNotExist) && (err != nil || !info.Mode().IsRegular()) {
			return errors.New("feedback.statePath must be a regular file")
		}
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
	return run(ctx, d, core, out)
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
