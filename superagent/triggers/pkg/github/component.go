package github

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
	"github.com/zoumo/mass/superagent/triggers/pkg/managed"
)

type Component struct {
	config    githubConfig
	token     string
	tokenFile corehttp.CredentialFileID
	control   *managed.Control
}

// Descriptor contains the configuration bindings Supervisor uses to isolate the
// GitHub child process. It contains no credential values.
type Descriptor struct {
	Source                         string
	CoreTokenEnv, UpstreamTokenEnv string
	StatusListen, DatabasePath     string
	UpstreamTokenFile              string
	FeedbackPath                   string
}

func Load(path string) (Component, error) {
	c, err := loadGitHubConfig(path, nil, "")
	return Component{config: c}, err
}

func LoadSupervised(path string, section io.Reader, coreEndpoint, databasePath string, control *managed.Control) (Component, error) {
	config, err := loadGitHubConfig(path, section, coreEndpoint)
	if err == nil && config.Auth.TokenFile == nil {
		err = errors.New("supervised GitHub requires an auth.tokenFile credential reference")
	}
	config.DatabasePath = databasePath
	return Component{config: config, control: control}, err
}

func (c Component) Describe() Descriptor {
	g := c.config
	var tokenEnv, tokenFile string
	if g.Auth.TokenEnv != nil {
		tokenEnv = *g.Auth.TokenEnv
	}
	if g.Auth.TokenFile != nil {
		tokenFile = *g.Auth.TokenFile
	}
	return Descriptor{
		Source:       githubSource,
		CoreTokenEnv: coreTokenEnv, UpstreamTokenEnv: tokenEnv,
		UpstreamTokenFile: tokenFile,
		StatusListen:      githubStatusListen, DatabasePath: g.DatabasePath,
	}
}

func (c Component) ValidateUpstreamToken(validate func(string) error) (Component, error) {
	if c.config.Auth.TokenFile == nil {
		return c, errors.New("supervised GitHub requires an auth.tokenFile credential reference")
	}
	token, identity, err := readGitHubTokenFile(*c.config.Auth.TokenFile)
	if err != nil {
		return c, err
	}
	if token, err = validateGitHubToken(token, "auth.tokenFile"); err != nil {
		return c, err
	}
	if err := validate(token); err != nil {
		return c, err
	}
	c.token, c.tokenFile = token, identity
	return c, nil
}

func (c Component) Check(ctx context.Context, out io.Writer) error {
	config, api, _, err := c.connect(ctx)
	if err != nil {
		return err
	}
	if err := checkGitHubDatabase(ctx, config.DatabasePath); err != nil {
		return err
	}
	if _, _, _, err := api.notificationPage(ctx, time.Time{}, 1, 1); err != nil {
		return fmt.Errorf("cannot read GitHub Notifications (token requires notifications or repo scope): %w", err)
	}
	return json.NewEncoder(out).Encode(map[string]string{"status": "notifications_checked"})
}

func (c Component) Serve(ctx context.Context, out io.Writer) error {
	config, api, core, err := c.connect(ctx)
	if err != nil {
		return err
	}
	return runGitHub(ctx, config, api, core, out, c.control)
}

func (c Component) connect(ctx context.Context) (githubConfig, *githubAPI, *coreclient.Client, error) {
	g := c.config
	token := c.token
	if token == "" {
		var err error
		if c.control != nil {
			return g, nil, nil, errors.New("managed GitHub credential was not validated")
		}
		token, err = g.Auth.resolve(ctx)
		if err != nil {
			return g, nil, nil, err
		}
	}
	coreToken := os.Getenv(coreTokenEnv)
	if token == coreToken {
		return g, nil, nil, errors.New("GitHub token must be distinct from the Core token")
	}
	const timeout = 5 * time.Second
	api := newGitHubAPI(githubAPIOrigin, token, timeout)
	if c.control != nil {
		api.managedTransport = newGitHubEgress(g.CoreEndpoint, coreToken, corehttp.GitHubEgressRequest{
			Token: token, File: c.tokenFile, PathHash: sha256.Sum256([]byte(*g.Auth.TokenFile)),
		})
	}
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
