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
	start, err := time.Parse(time.RFC3339Nano, startedAt)
	return err == nil && time.Since(start) >= 12*time.Second
}
