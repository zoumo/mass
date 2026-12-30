package backend_test

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/store"
)

func TestV5MetadataRejectsOldFormatWithoutChangingAuthority(t *testing.T) {
	for _, test := range []struct {
		backend string
		marker  string
		old     []byte
		name    string
	}{
		{backend: "file", marker: ".store.json", old: []byte(`{"format":3}`), name: "runtime.jsonl"},
		{backend: "sqlite", marker: ".metadata-sqlite.json", old: []byte(`{"format":4}`), name: "metadata-authority.sqlite"},
	} {
		t.Run(test.backend, func(t *testing.T) {
			dir := t.TempDir()
			config := metastore.Config{Backend: test.backend}
			authority, err := backend.Open(dir, config, false)
			require.NoError(t, err)
			_, err = authority.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}})
			require.NoError(t, err)
			require.NoError(t, authority.Close())
			path := filepath.Join(dir, test.name)
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			marker := filepath.Join(dir, test.marker)
			require.NoError(t, os.WriteFile(marker, test.old, 0o600))
			_, err = backend.Open(dir, config, false)
			require.ErrorContains(t, err, "use a new data directory")
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, before, after)
			identity, err := os.ReadFile(marker)
			require.NoError(t, err)
			require.Equal(t, test.old, identity)
		})
	}
}

func TestV5MetadataReservesNativeIdentityOnce(t *testing.T) {
	for _, backendName := range []string{"file", "sqlite"} {
		t.Run(backendName, func(t *testing.T) {
			authority, err := backend.Open(t.TempDir(), metastore.Config{Backend: backendName}, false)
			require.NoError(t, err)
			defer authority.Close()
			type result struct {
				session resource.Session
				err     error
			}
			responses := make(chan result, 2)
			var workers sync.WaitGroup
			start := make(chan struct{})
			owners := make(map[string]resource.Runtime)
			for _, name := range []string{"review", "other"} {
				owner, err := authority.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: name}})
				require.NoError(t, err)
				owners[name] = owner
			}
			require.NotEqual(t, owners["review"].Metadata.UID, owners["other"].Metadata.UID)
			for name, owner := range owners {
				workers.Go(func() {
					<-start
					session, err := authority.CreateSession(resource.Session{
						Metadata: resource.Metadata{Namespace: "demo", Name: name},
						Spec:     resource.SessionSpec{RuntimeRef: owner.Metadata.Name, Archived: true},
						Recovery: resource.SessionRecovery{RuntimeUID: owner.Metadata.UID},
						Status:   resource.SessionStatus{SessionID: uuid.NewString(), NativeID: "native/one", State: "offline"},
					})
					responses <- result{session, err}
				})
			}
			close(start)
			workers.Wait()
			close(responses)
			var accepted resource.Session
			var conflicts int
			for response := range responses {
				if errors.Is(response.err, store.ErrConflict) {
					conflicts++
					continue
				}
				require.NoError(t, response.err)
				accepted = response.session
			}
			require.Equal(t, 1, conflicts)
			require.Equal(t, "native/one", accepted.Status.NativeID)
			require.NotEqual(t, accepted.Status.NativeID, accepted.Status.SessionID)
			require.Equal(t, accepted.Metadata.UID, accepted.Status.SessionID)
			byName, err := authority.GetSession(resource.SessionRef{Namespace: "demo", Name: accepted.Metadata.Name})
			require.NoError(t, err)
			byID, err := authority.GetSession(resource.SessionRef{SessionID: accepted.Status.SessionID})
			require.NoError(t, err)
			require.Equal(t, accepted, byName)
			require.Equal(t, accepted, byID)
			require.True(t, byID.Spec.Archived)
			require.Equal(t, "offline", string(byID.Status.State))
			require.Equal(t, owners[accepted.Spec.RuntimeRef].Metadata.UID, byID.Recovery.RuntimeUID)
			_, err = authority.GetSession(resource.SessionRef{SessionID: accepted.Status.NativeID})
			require.ErrorIs(t, err, store.ErrNotFound)
		})
	}
}
