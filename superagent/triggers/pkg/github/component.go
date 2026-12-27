package github

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
	"github.com/zoumo/mass/superagent/triggers/internal/trigger"
	"github.com/zoumo/mass/superagent/triggers/pkg/managed"
)

type Component struct {
	config  githubConfig
	token   string
	control *managed.Control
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

// ResolveUpstreamToken reads the configured authentication source at startup.
func (c Component) ResolveUpstreamToken(ctx context.Context) (string, error) {
	return c.config.Auth.resolve(ctx)
}

// WithUpstreamToken binds the credential validated by the Supervisor entry point.
func (c Component) WithUpstreamToken(token string) Component {
	c.token = token
	return c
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
		token, err = c.ResolveUpstreamToken(ctx)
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
		api.checkCredential = supervisedGitHubCredentialCheck(g.CoreEndpoint, coreToken, token, c.Describe().UpstreamTokenFile)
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

func supervisedGitHubCredentialCheck(origin, coreToken, upstreamToken, tokenFile string) func(context.Context) error {
	client := trigger.HTTPClient(time.Second)
	tokenDigest := sha256.Sum256([]byte(upstreamToken))
	pathDigest := sha256.Sum256([]byte(tokenFile))
	digests := append(tokenDigest[:], pathDigest[:]...)
	unavailable := errors.New("github_core_credential_check_unavailable")
	return func(ctx context.Context) error {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+corehttp.GitHubCredentialPath, bytes.NewReader(digests))
		if err != nil {
			return unavailable
		}
		request.Header.Set("Authorization", "Bearer "+coreToken)
		response, err := client.Do(request)
		if err != nil {
			return unavailable
		}
		defer response.Body.Close()
		switch response.StatusCode {
		case http.StatusNoContent:
			return nil
		case http.StatusConflict:
			return errGitHubCredentialReuse
		default:
			return unavailable
		}
	}
}
