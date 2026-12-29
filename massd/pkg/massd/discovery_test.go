package massd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
)

func TestRuntimeDiscoveryRounds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rounds := make(chan time.Time, 3)
		var scans int
		release := make(chan struct{})
		unwinding := make(chan struct{})
		allowReturn := make(chan struct{})
		started := time.Now()
		stop := startRuntimeDiscovery(t.Context(), func(ctx context.Context) error {
			scans++
			rounds <- time.Now()
			if scans == 1 {
				<-release
				return errors.New("storage unavailable")
			}
			<-ctx.Done()
			close(unwinding)
			<-allowReturn
			return ctx.Err()
		})
		time.Sleep(discoveryInterval - time.Second)
		synctest.Wait()
		require.Empty(t, rounds)
		time.Sleep(time.Second + 2*discoveryInterval)
		synctest.Wait()
		require.Len(t, rounds, 1)
		require.Equal(t, started.Add(discoveryInterval), <-rounds)
		close(release)
		finished := time.Now()
		synctest.Wait()
		time.Sleep(discoveryInterval - time.Second)
		synctest.Wait()
		require.Empty(t, rounds)
		time.Sleep(time.Second)
		synctest.Wait()
		require.Len(t, rounds, 1)
		require.Equal(t, finished.Add(discoveryInterval), <-rounds)
		stopped := make(chan struct{})
		go func() {
			stop()
			close(stopped)
		}()
		<-unwinding
		synctest.Wait()
		select {
		case <-stopped:
			t.Fatal("stop returned before the scan unwound")
		default:
		}
		close(allowReturn)
		<-stopped
		time.Sleep(discoveryInterval)
		require.Empty(t, rounds)
	})
}

type discoveryRecords struct {
	read  func(string) (resource.Runtime, error)
	write func(resource.Runtime) (resource.Runtime, error)
}

func (records discoveryRecords) GetRuntime(name string) (resource.Runtime, error) {
	return records.read(name)
}

func (records discoveryRecords) CreateRuntime(entry resource.Runtime) (resource.Runtime, error) {
	return records.write(entry)
}

func TestRuntimeDiscoveryDeadlineAndCancellation(t *testing.T) {
	for _, cancelRound := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var created []string
			records := discoveryRecords{
				read: func(string) (resource.Runtime, error) { return resource.Runtime{}, store.ErrNotFound },
				write: func(entry resource.Runtime) (resource.Runtime, error) {
					created = append(created, entry.Metadata.Name)
					return entry, nil
				},
			}
			started := time.Now()
			err := discoverRuntimes(ctx, records, []runtimeDiscoverer{
				{name: "claude", discover: func(ctx context.Context, _ agent.DiscoverOptions) (agent.Installation, error) {
					<-ctx.Done()
					time.Sleep(100 * time.Millisecond)
					return agent.Installation{Executable: "/too-late"}, nil
				}},
				{name: "codex", discover: func(context.Context, agent.DiscoverOptions) (agent.Installation, error) {
					if cancelRound {
						cancel()
					}
					return agent.Installation{Executable: "/found"}, nil
				}},
			})
			if cancelRound {
				require.ErrorIs(t, err, context.Canceled)
				require.Empty(t, created)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []string{"codex"}, created)
			require.Equal(t, discoveryTimeout+100*time.Millisecond, time.Since(started))
		})
	}
}

func TestRuntimeDiscoveryDoesNotMaskStoreFailures(t *testing.T) {
	storageError := errors.New("storage unavailable")
	for _, scenario := range []struct {
		name, op        string
		initial, reread error
		want            error
		probes, writes  int
	}{
		{name: "read error", initial: storageError, want: storageError},
		{name: "conflict won by user", initial: store.ErrNotFound, op: "conflict", probes: 1, writes: 1},
		{name: "conflict disappeared", initial: store.ErrNotFound, reread: store.ErrNotFound, op: "conflict", want: store.ErrConflict, probes: 1, writes: 1},
		{name: "conflict reread failed", initial: store.ErrNotFound, reread: storageError, op: "conflict", want: storageError, probes: 1, writes: 1},
		{name: "write error", initial: store.ErrNotFound, op: "write", want: storageError, probes: 1, writes: 1},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var probes, reads, writes int
			records := discoveryRecords{
				read: func(string) (resource.Runtime, error) {
					reads++
					if reads == 1 {
						return resource.Runtime{}, scenario.initial
					}
					return resource.Runtime{}, scenario.reread
				},
				write: func(resource.Runtime) (resource.Runtime, error) {
					writes++
					if scenario.op == "conflict" {
						return resource.Runtime{}, store.ErrConflict
					}
					return resource.Runtime{}, storageError
				},
			}
			err := discoverRuntimes(t.Context(), records, []runtimeDiscoverer{
				{name: "codex", discover: func(context.Context, agent.DiscoverOptions) (agent.Installation, error) {
					probes++
					return agent.Installation{Executable: "/found"}, nil
				}},
			})
			require.ErrorIs(t, err, scenario.want)
			require.Equal(t, scenario.probes, probes)
			require.Equal(t, scenario.writes, writes)
		})
	}
}

func TestRuntimeDiscoveryPreservesConcurrentRuntimeCreation(t *testing.T) {
	for _, mode := range []string{"sqlite", "file"} {
		t.Run(mode, func(t *testing.T) {
			instance, err := Start(t.Context(), Options{
				DataDir: t.TempDir(), ExplicitRuntimesOnly: true, MetaStore: metastore.Config{Backend: mode},
				Transport: transport.Options{WriteTimeout: time.Second},
			})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, instance.Shutdown(context.Background())) })
			rpc, err := client.NewInProcess(instance.Handler().Connect, client.Options{
				WriteTimeout: time.Second, SubscriptionQueueCapacity: 8,
			})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, rpc.Close()) })
			probing, release := make(chan struct{}), make(chan struct{})
			finished := make(chan error, 1)
			var attempts int
			records := discoveryRecords{
				read: instance.service.GetRuntime,
				write: func(entry resource.Runtime) (resource.Runtime, error) {
					attempts++
					return instance.service.CreateRuntime(entry)
				},
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() {
				finished <- discoverRuntimes(ctx, records, []runtimeDiscoverer{
					{name: "codex", discover: func(ctx context.Context, _ agent.DiscoverOptions) (agent.Installation, error) {
						close(probing)
						select {
						case <-ctx.Done():
							return agent.Installation{}, ctx.Err()
						case <-release:
							return agent.Installation{Executable: "/found"}, nil
						}
					}},
				})
			}()
			<-probing
			var manual resource.Runtime
			err = rpc.CreateRuntime(t.Context(), resource.Runtime{
				Metadata: resource.Metadata{Name: "codex"},
				Spec: resource.RuntimeSpec{
					Type: "claude", Config: runtime.Config{}, PermissionPreset: agent.PermissionPresetManualReview,
				},
			}, &manual)
			close(release)
			require.NoError(t, <-finished)
			require.NoError(t, err)
			require.Equal(t, 1, attempts)
			var actual resource.Runtime
			require.NoError(t, rpc.GetRuntime(t.Context(), "codex", &actual))
			require.Equal(t, manual, actual)
		})
	}
}

func TestRuntimeDiscoveryLateInstallAndIsolation(t *testing.T) {
	for _, mode := range []string{"sqlite", "file"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			path := t.TempDir()
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("PATH", path)
			opts := Options{DataDir: dir, MetaStore: metastore.Config{Backend: mode}, Transport: transport.Options{WriteTimeout: time.Second}}
			instance, err := Start(t.Context(), opts)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, instance.Shutdown(context.Background())) })
			install := func(name, version string) string {
				t.Helper()
				log := filepath.Join(home, name)
				source := "#!/bin/sh\n[ \"$#\" = 1 ] && [ \"$1\" = --version ] || exit 1\nprintf x >> " + log + "\nprintf '%s\\n' '" + version + "'\n"
				require.NoError(t, os.WriteFile(filepath.Join(path, name), []byte(source), 0o700))
				return log
			}
			codexLog := install("codex", "codex-cli 99.0.0")
			claudeLog := install("claude", "99.0.0 (Claude Code)")
			scan := func() {
				t.Helper()
				require.NoError(t, discoverRuntimes(t.Context(), instance.service, undeclaredDiscoverers(nil)))
			}
			require.NoError(t, os.Remove(filepath.Join(path, "claude")))
			scan()
			before, err := instance.service.GetRuntime("codex")
			require.NoError(t, err)
			_, err = instance.service.GetRuntime("claude")
			require.ErrorIs(t, err, store.ErrNotFound)
			install("claude", "99.0.0 (Claude Code)")
			scan()
			scan()
			claude, err := instance.service.GetRuntime("claude")
			require.NoError(t, err)
			require.Equal(t, "stopped", claude.Status.State)
			after, err := instance.service.GetRuntime("codex")
			require.NoError(t, err)
			require.Equal(t, before, after)
			require.NoError(t, instance.Shutdown(t.Context()))
			for _, log := range []string{codexLog, claudeLog} {
				output, err := os.ReadFile(log)
				require.NoError(t, err)
				require.Equal(t, "x", string(output))
				require.NoError(t, os.Remove(log))
			}

			opts.DataDir = t.TempDir()
			opts.ExplicitRuntimesOnly = true
			opts.Runtimes = []RuntimeDeclaration{{Name: "worker", Type: "codex", Config: runtime.Config{}}}
			isolated, err := Start(t.Context(), opts)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, isolated.Shutdown(context.Background())) })
			require.Nil(t, isolated.stopDiscovery)
			items, err := isolated.service.ListRuntimes(resource.RuntimeQuery{})
			require.NoError(t, err)
			require.Len(t, items, 1)
			require.Equal(t, "worker", items[0].Metadata.Name)
			require.NoFileExists(t, codexLog)
			require.NoFileExists(t, claudeLog)
		})
	}
}
