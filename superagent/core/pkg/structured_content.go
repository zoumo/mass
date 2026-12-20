package core

import (
	"strings"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

// markdownContentData remains local for mutation command construction.
type markdownContentData struct {
	Text string `json:"text"`
}

func validateContentString(value, path string) error {
	if strings.TrimSpace(value) == "" || strings.ContainsRune(value, 0) {
		return model.Problem("invalid_argument", path+" must be nonblank and contain no NUL characters")
	}
	return nil
}
