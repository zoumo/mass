package resource

import (
	"strings"
	"unicode/utf8"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

const SessionTitleAnnotation = "session.title"

// ValidateSessionTitle checks the meaning of the title annotation. Ordinary
// annotations do not pass through this function.
func ValidateSessionTitle(value string) error {
	if !utf8.ValidString(value) {
		return runtime.InvalidArgument("Session title must be valid UTF-8")
	}
	if strings.TrimSpace(value) == "" || strings.ContainsRune(value, 0) {
		return runtime.InvalidArgument("Session title must be nonblank and must not contain NUL")
	}
	return nil
}
