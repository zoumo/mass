package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
	"github.com/zoumo/mass/superagent/triggers/internal/trigger"
	"github.com/zoumo/mass/superagent/triggers/internal/triggerdb"
)

type Component struct{ config githubConfig }

func Load(path string, section io.Reader, coreEndpoint string) (Component, error) {
	c, err := loadGitHubConfig(path, section, coreEndpoint)
	return Component{config: c}, err
}

func (c Component) Describe() trigger.Descriptor {
	g := c.config
	return trigger.Descriptor{
		Source:       githubSource,
		CoreTokenEnv: coreTokenEnv, UpstreamTokenEnv: githubTokenEnv,
		StatusListen: githubStatusListen, DatabasePath: g.DatabasePath,
	}
}

func (c Component) Check(ctx context.Context, out io.Writer) error {
	config, api, _, err := c.connect(ctx)
	if err != nil {
		return err
	}
	if err := triggerdb.CheckDestination(config.DatabasePath, githubDatabaseIdentity(config)); err != nil {
		return err
	}
	if _, _, _, err := api.notificationPage(ctx, time.Time{}, 1, 1); err != nil {
		return fmt.Errorf("cannot read GitHub Notifications (classic PAT with notifications or repo scope): %w", err)
	}
	return json.NewEncoder(out).Encode(map[string]string{"status": "notifications_checked"})
}

func (c Component) Serve(ctx context.Context, out io.Writer) error {
	config, api, core, err := c.connect(ctx)
	if err != nil {
		return err
	}
	return runGitHub(ctx, config, api, core, out)
}

func (c Component) connect(ctx context.Context) (githubConfig, *githubAPI, *coreclient.Client, error) {
	g := c.config
	token, coreToken := os.Getenv(githubTokenEnv), os.Getenv(coreTokenEnv)
	if token == "" || strings.ContainsAny(token, " \t\r\n") || token == coreToken {
		return g, nil, nil, errors.New("SUPERAGENT_GITHUB_TOKEN must contain a non-whitespace PAT distinct from the Core token")
	}
	const timeout = 5 * time.Second
	api := newGitHubAPI(githubEndpoint(), token, timeout)
	id, err := api.accountID(ctx)
	if err != nil {
		return g, nil, nil, fmt.Errorf("cannot identify GitHub account: %w", err)
	}
	g.AccountID = id
	core, err := coreclient.New(g.CoreEndpoint, timeout, coreToken, githubSource, g.AccountID)
	if err != nil {
		return g, nil, nil, err
	}
	return g, api, core, nil
}
