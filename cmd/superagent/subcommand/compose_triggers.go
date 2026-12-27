package subcommand

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zoumo/mass/internal/childproc"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
)

const (
	triggerShutdownTimeout          = 20 * time.Second
	triggerPreflightShutdownTimeout = time.Second
)

type composeTrigger struct {
	kind          string
	config        []byte
	component     triggerComponent
	binding       triggerDescriptor
	upstreamToken string
}

var composeSQLiteSuffixes = [...]string{"", ".lock", triggerInstanceLock, "-wal", "-shm", "-journal"}

func (t *composeTrigger) name() string { return "triggers." + t.kind }

func (t *composeTrigger) processSpec(executable, action, path, coreEndpoint string, environment []string) childproc.Spec {
	spec := childproc.Spec{
		Program: executable, Args: []string{managedTriggerEntry, t.kind, action, "--config", path, "--compose-core-endpoint", coreEndpoint},
		Env: environment, Input: t.config, TermGrace: triggerShutdownTimeout,
	}
	spec.Args = append(spec.Args, managedParentArgs()...)
	if t.kind == triggerGitHub {
		// Compose supplies the same credential to preflight and serve over stdin.
		spec.Input = append([]byte(t.upstreamToken+"\n"), t.config...)
	}
	return spec
}

func (t *composeTrigger) check(ctx context.Context, executable, path, coreEndpoint string, environment []string) error {
	// Use the CLI's Component.Check with the same environment as the collector,
	// including for any DWS CLI commands started by preflight.
	ctx, cancel := context.WithTimeout(ctx, triggerStartupTimeout)
	defer cancel()
	spec := t.processSpec(executable, "check", path, coreEndpoint, environment)
	spec.TermGrace = triggerPreflightShutdownTimeout
	child, err := childproc.Start(ctx, spec)
	if err != nil {
		return fmt.Errorf("%s preflight: %w", t.name(), err)
	}
	result, err := child.Wait(ctx)
	if err != nil {
		stopped, _ := child.Stop(context.WithoutCancel(ctx))
		return fmt.Errorf("%s preflight: %w", t.name(), errors.Join(err, stopped.CleanupErr))
	}
	if result.CleanupErr != nil {
		return fmt.Errorf("%s preflight: %w", t.name(), errors.Join(result.WaitErr, result.CleanupErr))
	}
	if result.WaitErr != nil {
		var failure struct {
			Error model.Error `json:"error"`
		}
		if json.Unmarshal([]byte(result.StderrTail), &failure) == nil && failure.Error.Message != "" {
			return fmt.Errorf("%s preflight: %s", t.name(), failure.Error.Message)
		}
		return fmt.Errorf("%s preflight: %w", t.name(), result.WaitErr)
	}
	if result.Escalated {
		return fmt.Errorf("%s preflight exceeded cleanup timeout", t.name())
	}
	return nil
}

func prepareComposeTriggers(path string, sections map[string][]byte, config coreserver.Config) ([]composeTrigger, error) {
	if len(sections) == 0 {
		return nil, nil
	}
	coreHost, _, _ := net.SplitHostPort(config.Listen) // Validated by Core.
	probeHost := coreHost
	if probeHost == "" {
		probeHost = "::"
	}
	probeURL := url.URL{Scheme: "http", Host: net.JoinHostPort(probeHost, "1")}
	probe := childHTTPOrigin(probeURL.String(), coreHost)
	if probe == nil {
		return nil, errors.New("core configuration: cannot determine the Trigger connection origin")
	}
	var configured []composeTrigger
	statePaths := make(map[string]string)
	if err := reserveComposePath(statePaths, path, "Compose configuration"); err != nil {
		return nil, err
	}
	if err := reserveComposePath(statePaths, config.DataDir, "core dataDir"); err != nil {
		return nil, err
	}
	for _, kind := range []string{triggerGitHub, triggerDWS} {
		section, enabled := sections[kind]
		if !enabled {
			continue
		}
		t := composeTrigger{kind: kind, config: section}
		component, binding, err := loadTrigger(kind, path, bytes.NewReader(section), probe.String())
		if err != nil {
			return nil, fmt.Errorf("%s configuration (using core.listen): %w", t.name(), err)
		}
		t.component = component
		t.binding = binding
		if err := t.reserveState(statePaths); err != nil {
			return nil, err
		}
		configured = append(configured, t)
	}
	for _, trigger := range configured {
		resourcePaths := make(map[string]string)
		if err := trigger.reserveState(resourcePaths); err != nil {
			return nil, err
		}
		if _, err := checkComposePath(resourcePaths, config.Sessions.Router.Workspace, routerField); err != nil {
			return nil, err
		}
		if trigger.kind == triggerGitHub {
			for _, item := range composeCredentialPaths(config, configured) {
				if item.file != "" {
					if _, err := checkComposePath(resourcePaths, item.file, item.owner); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	return configured, nil
}

func (t *composeTrigger) resolveUpstreamToken(ctx context.Context, config coreserver.Config, triggerToken string) error {
	if t.kind != triggerGitHub {
		return nil
	}
	component, ok := t.component.(interface {
		ResolveUpstreamToken(context.Context) (string, error)
	})
	if !ok {
		return errors.New("GitHub Trigger does not expose credential resolution")
	}
	token, err := component.ResolveUpstreamToken(ctx)
	if err != nil || token == "" {
		return err
	}
	if err := config.CheckUpstreamToken(token, triggerToken); err != nil {
		return err
	}
	t.upstreamToken = token
	t.component = bindTriggerToken(t.component, token)
	return nil
}

func (t *composeTrigger) reserveState(paths map[string]string) error {
	for _, suffix := range composeSQLiteSuffixes {
		if err := reserveComposePath(paths, t.binding.DatabasePath+suffix, t.name()+" state database"); err != nil {
			return err
		}
	}
	if t.kind == triggerDWS {
		if err := reserveComposePath(paths, t.binding.DatabasePath+".dws-sends", t.name()+" send evidence"); err != nil {
			return err
		}
	}
	if t.binding.FeedbackPath != "" {
		for _, suffix := range []string{"", ".lock"} {
			if err := reserveComposePath(paths, t.binding.FeedbackPath+suffix, t.name()+" feedback state"); err != nil {
				return err
			}
		}
	}
	return nil
}

func reserveComposePath(paths map[string]string, path, field string) error {
	canonical, err := checkComposePath(paths, path, field)
	if err != nil {
		return err
	}
	paths[canonical] = field
	return nil
}

func checkComposePath(paths map[string]string, path, field string) (string, error) {
	canonical, err := resolveComposePath(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("%s: cannot resolve the configured path", field)
	}
	separator := string(filepath.Separator)
	for reserved, owner := range paths {
		if canonical == reserved || strings.HasPrefix(canonical, strings.TrimSuffix(reserved, separator)+separator) ||
			strings.HasPrefix(reserved, strings.TrimSuffix(canonical, separator)+separator) {
			return "", fmt.Errorf("%s conflicts with %s", field, owner)
		}
	}
	return canonical, nil
}

// Resolve existing symlinks even when the configured state does not yet exist.
func resolveComposePath(path string) (string, error) {
	if _, err := os.Lstat(path); err == nil {
		return filepath.EvalSymlinks(path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	parent := filepath.Dir(path)
	if parent == path {
		return "", os.ErrNotExist
	}
	resolved, err := resolveComposePath(parent)
	return filepath.Join(resolved, filepath.Base(path)), err
}

func composeChildEnvironment(environment []string, configured []composeTrigger, kind, triggerToken string) []string {
	filtered := make([]string, 0, len(environment)+1)
	for _, item := range environment {
		name, _, _ := strings.Cut(item, "=")
		scoped := false
		for _, t := range configured {
			if name == t.binding.CoreTokenEnv || name == t.binding.UpstreamTokenEnv {
				scoped = true
				break
			}
		}
		if !scoped {
			filtered = append(filtered, item)
		}
	}
	for _, t := range configured {
		if t.kind == kind {
			return append(filtered, t.binding.CoreTokenEnv+"="+triggerToken)
		}
	}
	return filtered
}

func triggerStartupEndpoint(line []byte, listen string) (*url.URL, error) {
	var record struct {
		Endpoint string `json:"statusEndpoint"`
		Status   string `json:"status"`
	}
	if err := json.Unmarshal(line, &record); err != nil || record.Status != "starting" {
		return nil, errors.New("invalid Trigger startup record")
	}
	host, _, _ := net.SplitHostPort(listen)
	endpoint := childHTTPOrigin(record.Endpoint, host)
	if endpoint == nil {
		return nil, errors.New("invalid Trigger status endpoint")
	}
	return endpoint, nil
}

func stopComposeTriggers(children []*childProcess, startupComplete bool) error {
	var result error
	if !startupComplete {
		for _, child := range slices.Backward(children) {
			result = errors.Join(result, child.stop())
		}
		return result
	}
	failures := make([]error, len(children))
	var wait sync.WaitGroup
	for i, child := range children {
		wait.Go(func() {
			failures[i] = child.stop()
		})
	}
	wait.Wait()
	return errors.Join(failures...)
}

type composeResourcePath struct{ file, owner string }

func composeCredentialPaths(source coreserver.Config, triggers []composeTrigger) []composeResourcePath {
	var protected []composeResourcePath
	if source.Massd != nil {
		protected = append(protected, composeResourcePath{source.Massd.TokenFile, "core.massd.tokenFile"})
	}
	if source.MetricsQuery != nil {
		protected = append(protected, composeResourcePath{source.MetricsQuery.CredentialFile, "core.metricsQuery.credentialFile"})
	}
	if source.TraceQuery != nil {
		protected = append(protected, composeResourcePath{source.TraceQuery.CredentialFile, "core.traceQuery.credentialFile"})
	}
	if source.RemoteComputer != nil {
		cua := source.RemoteComputer.CUA
		protected = append(protected, composeResourcePath{cua.CAFile, "core.remoteComputer.cua.caFile"},
			composeResourcePath{cua.Auth.AdminTokenFile, "core.remoteComputer.cua.auth.adminTokenFile"},
			composeResourcePath{cua.Auth.AccessTokenFile, "core.remoteComputer.cua.auth.accessTokenFile"})
	}
	for _, trigger := range triggers {
		protected = append(protected, composeResourcePath{trigger.binding.UpstreamTokenFile, trigger.name() + ".auth.tokenFile"})
	}
	return protected
}
