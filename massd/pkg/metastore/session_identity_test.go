package metastore_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

func TestSessionImportPlaceholderReleasesBothKeys(t *testing.T) {
	for _, authority := range []string{"sqlite", "file"} {
		t.Run(authority, func(t *testing.T) {
			metadata, _ := open(t, authority)
			candidate := session("demo", "reserved", "native/reserved")
			candidate.Recovery.ImportPending = true
			candidate.Status.State = "opening"
			pending, err := metadata.CreateSession(candidate)
			require.NoError(t, err)
			otherName := session("demo", "different", candidate.Status.NativeID)
			otherName.Status.SessionID = testSessionID("other-uid")
			otherName.Spec.RuntimeRef = "different"
			_, err = metadata.CreateSession(otherName)
			require.ErrorIs(t, err, store.ErrConflict)
			otherNative := session("demo", candidate.Metadata.Name, "different-native")
			_, err = metadata.CreateSession(otherNative)
			require.ErrorIs(t, err, store.ErrConflict)
			require.NoError(t, metadata.DeleteSession(resource.SessionRef{SessionID: pending.Metadata.UID}, pending.Metadata.ResourceVersion))

			candidate.Status.SessionID = testSessionID("retry-uid")
			retry, err := metadata.CreateSession(candidate)
			require.NoError(t, err)
			ref := resource.SessionRef{NativeID: candidate.Status.NativeID}
			require.ErrorIs(t, metadata.DeleteSession(ref, pending.Metadata.ResourceVersion), store.ErrConflict)
			retry.Recovery.ImportPending = false
			retry.Status.State = "offline"
			committed, err := metadata.UpdateSession(retry)
			require.NoError(t, err)
			require.ErrorIs(t, metadata.DeleteSession(ref, committed.Metadata.ResourceVersion), runtime.ErrFailedPrecondition)
			committed.Recovery.ImportPending = true
			committed.Status.State = "opening"
			_, err = metadata.UpdateSession(committed)
			require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
		})
	}
}

func TestFreshHandoffKeepsLegacyTargetReservation(t *testing.T) {
	for _, authority := range []string{"sqlite", "file"} {
		t.Run(authority, func(t *testing.T) {
			metadata, dir := open(t, authority)
			initial := session("demo", "original", "old-native")
			initial.Recovery.RuntimeUID = "first-runtime-uid"
			original, err := metadata.CreateSession(initial)
			require.NoError(t, err)
			previous := resource.SessionTarget{
				NativeID: original.Status.NativeID, Spec: original.Spec.SessionSpec, RuntimeUID: original.Recovery.RuntimeUID,
			}
			legacy := original
			legacy.Recovery.Route++
			legacy.Recovery.RuntimeUID = "second-runtime-uid"
			legacy.Recovery.Previous = map[string]resource.SessionTarget{original.Spec.RuntimeRef: previous}
			legacy.Spec.RuntimeRef, legacy.Status.NativeID = "second-runtime", "second-native"
			legacy, err = metadata.UpdateSession(legacy)
			require.NoError(t, err)
			require.NoError(t, metadata.Close())

			reopened, err := backend.Open(dir, metastore.Config{Backend: authority}, false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.Close()) })
			next := legacy
			next.Recovery.Route++
			next.Recovery.RuntimeUID, next.Spec.RuntimeRef = previous.RuntimeUID, original.Spec.RuntimeRef
			next.Recovery.Retired = map[uint64]resource.RetiredSessionTarget{
				legacy.Recovery.Route: {RuntimeRef: legacy.Spec.RuntimeRef, RuntimeUID: legacy.Recovery.RuntimeUID, NativeID: legacy.Status.NativeID},
			}

			next.Status.NativeID = previous.NativeID
			_, err = reopened.UpdateSession(next)
			require.ErrorIs(t, err, store.ErrConflict)
			next.Status.NativeID = "fresh-native"
			current, err := reopened.UpdateSession(next)
			require.NoError(t, err)
			require.Equal(t, original.Metadata.UID, current.Metadata.UID)
			require.Equal(t, previous, current.Recovery.Previous[original.Spec.RuntimeRef])
			for _, native := range []string{previous.NativeID, legacy.Status.NativeID} {
				_, err := reopened.GetSession(resource.SessionRef{NativeID: native})
				require.ErrorIs(t, err, store.ErrNotFound)
				adopt := session("demo", "adopt", native)
				adopt.Status.SessionID = testSessionID("adopt-uid")
				_, err = reopened.CreateSession(adopt)
				require.ErrorIs(t, err, store.ErrConflict)
			}
		})
	}
}

func TestSessionCurrentNativeIDAndPendingRelease(t *testing.T) {
	for _, authority := range []string{"sqlite", "file"} {
		t.Run(authority, func(t *testing.T) {
			metadata, dir := open(t, authority)
			original := session("demo", "original", "first-native")
			original.Recovery.RuntimeUID = "first-runtime-uid"
			saved, err := metadata.CreateSession(original)
			require.NoError(t, err)
			firstRef := resource.SessionRef{NativeID: "first-native"}
			secondRef := resource.SessionRef{NativeID: "second-native"}
			target := resource.SessionTarget{
				NativeID: saved.Status.NativeID, Spec: saved.Spec.SessionSpec, RuntimeUID: saved.Recovery.RuntimeUID,
			}
			saved.Recovery.Previous = map[string]resource.SessionTarget{saved.Spec.RuntimeRef: target}
			saved.Recovery.Route++
			saved.Recovery.RuntimeUID = "second-runtime-uid"
			saved.Spec.RuntimeRef, saved.Status.NativeID = "second-runtime", secondRef.NativeID
			switched, err := metadata.UpdateSession(saved)
			require.NoError(t, err)
			got, err := metadata.GetSession(secondRef)
			require.NoError(t, err)
			require.Equal(t, switched, got)
			_, err = metadata.GetSession(firstRef)
			require.ErrorIs(t, err, store.ErrNotFound)

			adopt := session("demo", "adopt", firstRef.NativeID)
			adopt.Status.SessionID = testSessionID("adopt-uid")
			adopt.Spec.RuntimeRef = "third-runtime"
			_, err = metadata.CreateSession(adopt)
			require.ErrorIs(t, err, store.ErrConflict)
			require.NoError(t, metadata.Close())
			reopened, err := backend.Open(dir, metastore.Config{Backend: authority}, false)
			require.NoError(t, err)
			defer func() { require.NoError(t, reopened.Close()) }()
			_, err = reopened.CreateSession(adopt)
			require.ErrorIs(t, err, store.ErrConflict)
			target.ReleaseConfirmed = true
			switched.Recovery.Previous[original.Spec.RuntimeRef] = target
			switched, err = reopened.UpdateSession(switched)
			require.NoError(t, err)
			adopted, err := reopened.CreateSession(adopt)
			require.NoError(t, err)
			got, err = reopened.GetSession(firstRef)
			require.NoError(t, err)
			require.Equal(t, adopted, got)
			got, err = reopened.GetSession(secondRef)
			require.NoError(t, err)
			require.Equal(t, switched, got)
			require.Equal(t, target, got.Recovery.Previous[original.Spec.RuntimeRef])
		})
	}
}
