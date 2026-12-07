package resource

import (
	"regexp"
	"strings"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

const (
	labelMaxName   = 63
	labelMaxPrefix = 253
)

var labelPrefix = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

// ValidateLabels checks Kubernetes label key and value lexical rules. Labels
// do not participate in identity, selection or indexing in this version.
func ValidateLabels(labels map[string]string) error {
	for key, value := range labels {
		if !validLabelKey(key) || value != "" && !validLabelName(value) {
			return runtime.InvalidArgument("invalid metadata label")
		}
	}
	return nil
}

func validLabelKey(key string) bool {
	if len(key) == 0 || len(key) > labelMaxPrefix+1+labelMaxName {
		return false
	}
	prefix, name, qualified := strings.Cut(key, "/")
	if qualified {
		if len(prefix) > labelMaxPrefix || !labelPrefix.MatchString(prefix) {
			return false
		}
		return validLabelName(name)
	}
	return validLabelName(key)
}

func validLabelName(name string) bool {
	if len(name) == 0 || len(name) > labelMaxName {
		return false
	}
	for index := range len(name) {
		char := name[index]
		if !labelAlphanumeric(char) && char != '-' && char != '_' && char != '.' {
			return false
		}
	}
	return labelAlphanumeric(name[0]) && labelAlphanumeric(name[len(name)-1])
}

func labelAlphanumeric(char byte) bool {
	return char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9'
}
