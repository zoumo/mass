// Package massd owns the MASS Service lifecycle for standalone and embedded deployments.
package massd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/zoumo/agent-sdk-go/agent"

	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
	"github.com/zoumo/mass/massd/pkg/runtime/codex"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
)

const (
	settlementTimeout = 10 * time.Second
	drainTimeout      = 5 * time.Second
	// ShutdownTimeout allows both Service settlement and RPC drain to complete.
	ShutdownTimeout     = settlementTimeout + drainTimeout
	DefaultWriteTimeout = 10 * time.Second
)

// Options configures one MASS instance. The data directory must be absolute.
type Options struct {
	DataDir                         string
	Runtimes                        []RuntimeDeclaration
	MetaStore                       metastore.Config
	SessionIdleTimeout              time.Duration
	PrototypeAutoApprovePermissions bool
	Transport                       transport.Options
}

type RuntimeDeclaration struct {
	Name   string
	Type   string
	Config runtime.Config
}

// Instance retains exclusive ownership of its data directory and serves both
// in-process and WebSocket clients through one RPC endpoint.
type Instance struct {
	handler      *transport.Server
	service      *service.Service
	meta         backend.Store
	history      *eventfile.Store
	shutdownOnce sync.Once
	shutdownErr  error
}

func Start(ctx context.Context, opts Options) (_ *Instance, result error) {
	if opts.SessionIdleTimeout < 0 {
		return nil, errors.New("session idle timeout must not be negative")
	}
	if opts.Transport.WriteTimeout <= 0 {
		return nil, errors.New("write timeout must be positive")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dataDir, err := canonicalDataDir(opts.DataDir)
	if err != nil {
		return nil, err
	}
	meta, err := backend.Open(dataDir, opts.MetaStore, false)
	if err != nil {
		return nil, dataDirectoryError(err)
	}
	history, err := eventfile.Open(dataDir, false) //nolint:contextcheck // Store startup validates on-disk authority while holding the process-owned lock.
	if err != nil {
		return nil, errors.Join(dataDirectoryError(err), meta.Close())
	}
	var policy service.InteractionPolicy
	if opts.PrototypeAutoApprovePermissions {
		policy = autoApprovePrototypePermissions
	}
	traces, metrics := opts.Transport.TracerProvider, opts.Transport.MeterProvider

	factories := map[string]runtime.CoreFactory{
		"codex":  codex.Factory{TracerProvider: traces, MeterProvider: metrics},
		"claude": claude.Factory{TracerProvider: traces, MeterProvider: metrics},
	}
	svc := service.NewWithOptions(meta, history, runtime.NewCoreRegistry(factories), service.Options{
		InteractionPolicy:  policy,
		SessionIdleTimeout: opts.SessionIdleTimeout,
		TracerProvider:     traces,
		MeterProvider:      metrics,
	})
	instance := &Instance{service: svc, meta: meta, history: history}
	defer func() {
		if result != nil {
			result = errors.Join(result, instance.Shutdown(context.WithoutCancel(ctx)))
		}
	}()
	if err := svc.Prepare(ctx); err != nil {
		return nil, err
	}
	if err := registerRuntimes(svc, opts.Runtimes, factories); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	instance.handler, err = transport.New(svc, opts.Transport)
	if err != nil {
		return nil, err
	}
	return instance, nil
}

// Handler shares one connection registry across all transport entry points.
func (i *Instance) Handler() *transport.Server { return i.handler }

// Shutdown closes admission, settles Service work, drains RPC connections,
// then releases the stores if Service ownership was settled.
func (i *Instance) Shutdown(ctx context.Context) error {
	i.shutdownOnce.Do(func() {
		if i.handler != nil {
			i.handler.CloseAdmission()
		}
		settled, settleErr := settleService(ctx, i.service, settlementTimeout)
		var drainErr error
		if i.handler != nil {
			drainCtx, cancel := context.WithTimeout(ctx, drainTimeout)
			defer cancel()
			drainErr = i.handler.DrainAndClose(drainCtx)
		}
		i.shutdownErr = errors.Join(settleErr, drainErr, closeStores(settled && drainErr == nil, i.history, i.meta))
	})
	return i.shutdownErr
}

func (d RuntimeDeclaration) spec() resource.RuntimeSpec {
	spec := resource.RuntimeSpec{Type: d.Type, Config: d.Config}
	if d.Name == "codex" || d.Name == "claude" {
		spec.PermissionPreset = agent.PermissionPresetFullAccess
	}
	return spec
}

func registerRuntimes(svc *service.Service, declarations []RuntimeDeclaration, factories map[string]runtime.CoreFactory) error {
	seen := make(map[string]bool, len(declarations))
	var missing []resource.Runtime
	for index, declaration := range declarations {
		name := declaration.Name
		if seen[name] {
			return fmt.Errorf("runtimes[%d].name: duplicate runtime %q", index, name)
		}
		seen[name] = true
		if factories[declaration.Type] == nil {
			return fmt.Errorf("runtimes[%d].type: unsupported runtime type", index)
		}
		spec := declaration.spec()
		if err := svc.ValidateRuntimeSpec(spec); err != nil {
			if _, connect := spec.Config["connect"]; connect {
				if _, launch := spec.Config["launch"]; launch {
					return fmt.Errorf("runtimes[%d].config: launch and connect are mutually exclusive", index)
				}
				return fmt.Errorf("runtimes[%d].config.connect: expected only a valid Codex connect.url", index)
			}
			return fmt.Errorf("runtimes[%d].config: expected {} or a valid launch object", index)
		}
		stored, err := svc.GetRuntime(name)
		switch {
		case errors.Is(err, runtime.ErrInvalidArgument):
			return fmt.Errorf("runtimes[%d].name: invalid runtime name", index)
		case errors.Is(err, store.ErrNotFound):
			missing = append(missing, resource.Runtime{Metadata: resource.Metadata{Name: name}, Spec: spec})
			continue
		case err != nil:
			return err
		}
		if stored.Spec.Type != spec.Type {
			return fmt.Errorf("runtimes[%d].type conflicts with stored runtime %q", index, name)
		}
		want, err := json.Marshal(spec.Config)
		if err != nil {
			return fmt.Errorf("runtimes[%d].config: invalid JSON", index)
		}
		have, err := json.Marshal(stored.Spec.Config)
		if err != nil || !bytes.Equal(have, want) {
			return fmt.Errorf("runtimes[%d].config conflicts with stored runtime %q", index, name)
		}
	}
	for _, name := range []string{"claude", "codex"} {
		if seen[name] {
			continue
		}
		_, err := svc.GetRuntime(name)
		switch {
		case err == nil:
			continue
		case !errors.Is(err, store.ErrNotFound):
			return err
		}
		defaultRuntime := RuntimeDeclaration{Name: name, Type: name, Config: runtime.Config{}}
		missing = append(missing, resource.Runtime{
			Metadata: resource.Metadata{Name: name},
			Spec:     defaultRuntime.spec(),
		})
	}
	for _, entry := range missing {
		if _, err := svc.CreateRuntime(entry); err != nil {
			return err
		}
	}
	return nil
}

func settleService(parent context.Context, svc interface {
	Shutdown(context.Context) error
}, timeout time.Duration,
) (bool, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	err := svc.Shutdown(ctx)
	return err == nil, err
}

// closeStores releases the single-writer data directory only after Service
// settlement. On an abandoned settlement the process must keep ownership until
// exit rather than let another instance take over unfinished work.
func closeStores(release bool, stores ...interface{ Close() error }) error {
	if !release {
		return nil
	}
	var result error
	for _, store := range stores {
		result = errors.Join(result, store.Close())
	}
	return result
}

func canonicalDataDir(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("absolute data directory required")
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	return filepath.Clean(resolved), nil
}

func dataDirectoryError(err error) error {
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
		return &runtime.OperationError{
			Code:    "conflict",
			Reason:  "data_directory_in_use",
			Message: "Another MASS instance owns this data directory",
		}
	}
	return err
}
