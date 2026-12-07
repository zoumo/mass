package resource

import (
	"strings"
	"unicode/utf8"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

const SessionTitleAnnotation = "session.title"

func ValidateSessionAnnotation(key, value string) error {
	if !utf8.ValidString(key) || !utf8.ValidString(value) {
		return runtime.InvalidArgument("Session annotations must be valid UTF-8")
	}
	if key == SessionTitleAnnotation && (strings.TrimSpace(value) == "" || strings.ContainsRune(value, 0)) {
		return runtime.InvalidArgument("Session title must be nonblank and must not contain NUL")
	}
	return nil
}
