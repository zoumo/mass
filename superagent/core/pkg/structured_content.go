package core

import (
	"strings"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

func structuredContentInputSchema() map[string]any { return model.StructuredContentInputSchema() }

// markdownContentData remains local for mutation command construction.
type markdownContentData struct {
	Text string `json:"text"`
}

func validateContentString(value, path string) error {
	if strings.TrimSpace(value) == "" || strings.ContainsRune(value, 0) {
		return problem("invalid_argument", path+" must be nonblank and contain no NUL characters")
	}
	return nil
}
