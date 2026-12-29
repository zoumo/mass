package github

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode"

	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
)

type githubAuth struct {
	TokenFile *string `yaml:"tokenFile"`
	GHUser    *string `yaml:"ghUser"`
	TokenEnv  *string `yaml:"tokenEnv"`
}

var (
	githubUserPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
	tokenEnvPattern   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

func (a *githubAuth) validate(configDir string) error {
	selected := 0
	for _, field := range []*string{a.TokenFile, a.GHUser, a.TokenEnv} {
		if field != nil {
			selected++
		}
	}
	if selected != 1 {
		return errors.New("auth must specify exactly one of tokenFile, ghUser, or tokenEnv")
	}
	switch {
	case a.TokenFile != nil:
		if strings.TrimSpace(*a.TokenFile) == "" {
			return errors.New("auth.tokenFile must contain a file path")
		}
		if !filepath.IsAbs(*a.TokenFile) {
			path := filepath.Join(configDir, *a.TokenFile)
			a.TokenFile = &path
		}
	case a.GHUser != nil:
		if !githubUserPattern.MatchString(*a.GHUser) {
			return errors.New("auth.ghUser must contain a GitHub.com username")
		}
	case a.TokenEnv != nil:
		if !tokenEnvPattern.MatchString(*a.TokenEnv) || *a.TokenEnv == coreTokenEnv {
			return errors.New("auth.tokenEnv must name an environment variable distinct from the Core token variable")
		}
	}
	return nil
}

func (a *githubAuth) resolve(ctx context.Context) (string, corehttp.CredentialFileID, error) {
	var noFile corehttp.CredentialFileID
	switch {
	case a.TokenFile != nil:
		token, file, err := readGitHubTokenFile(*a.TokenFile)
		if err != nil {
			return "", noFile, err
		}
		token, err = validateGitHubToken(token, "auth.tokenFile")
		return token, file, err
	case a.GHUser != nil:
		token, err := readGHUserToken(ctx, *a.GHUser)
		if err != nil {
			return "", noFile, err
		}
		token, err = validateGitHubToken(token, "auth.ghUser")
		return token, noFile, err
	case a.TokenEnv != nil:
		token, err := validateGitHubToken(os.Getenv(*a.TokenEnv), "auth.tokenEnv")
		return token, noFile, err
	default:
		return "", noFile, errors.New("GitHub authentication source is missing")
	}
}

func validateGitHubToken(token, source string) (string, error) {
	if token == "" || strings.ContainsFunc(token, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) {
		return "", errors.New(source + " must provide a token without whitespace or control characters")
	}
	return token, nil
}

func readGitHubTokenFile(path string) (string, corehttp.CredentialFileID, error) {
	invalid := errors.New("auth.tokenFile must be a readable private regular file")
	var identity corehttp.CredentialFileID
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", identity, invalid
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return "", identity, invalid
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return "", identity, invalid
	}
	return strings.TrimSpace(string(data)), corehttp.OpenedCredentialFileID(info), nil
}

func readGHUserToken(ctx context.Context, user string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gh", "auth", "token", "--hostname", "github.com", "--user", user)
	cmd.WaitDelay = time.Second
	cmd.Env = append(cmd.Environ(), "GH_TOKEN=", "GITHUB_TOKEN=", "GH_ENTERPRISE_TOKEN=", "GITHUB_ENTERPRISE_TOKEN=", coreTokenEnv+"=", "GH_PROMPT_DISABLED=1")
	cmd.Stderr = io.Discard
	output, err := cmd.Output()
	switch {
	case ctx.Err() != nil:
		return "", ctx.Err()
	case errors.Is(err, exec.ErrNotFound):
		return "", errors.New("auth.ghUser requires gh on PATH")
	case err != nil:
		return "", errors.New("auth.ghUser could not obtain a token from gh")
	}
	return strings.TrimSpace(string(output)), nil
}
