package session

import (
	goruntime "runtime"
	"time"

	"github.com/zoumo/mass/massd/pkg/resource"
)

// RequiresRuntimeStop reports whether a binding needs an explicit Runtime stop
// before its writer can be reused safely.
func RequiresRuntimeStop(b SessionBinding) bool {
	return b.RuntimeType != "claude" || (goruntime.GOOS != "darwin" && goruntime.GOOS != "linux")
}

func CanReplaceAfterTimeout(b SessionBinding, observed resource.Session) bool {
	return observed.Status.State == "offline" && observed.Status.Reason == resource.SessionReasonOwnerReleased &&
		observed.Metadata.ResourceVersion != "" && RecoveryExpired(b.Recovery.ResumeStartedAt)
}

func RecoveryExpired(startedAt string) bool {
	return startedAt != "" && startedAt <= time.Now().UTC().Add(-12*time.Second).Format(time.RFC3339Nano)
}
