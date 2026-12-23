package triggeridentity

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	SourceHeader  = "X-Superagent-Source"
	AccountHeader = "X-Superagent-Account-Id"
	GitHubSource  = "github"
)

var (
	identifier              = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)
	githubRepositoryPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9_.-]{1,100}$`)
)

func ValidGitHubRepository(repo string) bool {
	return githubRepositoryPattern.MatchString(repo) && !strings.HasSuffix(repo, "/.") && !strings.HasSuffix(repo, "/..")
}

func IsCanonicalGitHubIssueThread(threadID string) bool {
	path, ok := strings.CutPrefix(threadID, "https://github.com/")
	if !ok {
		return false
	}
	parts := strings.SplitN(path, "/", 4)
	if len(parts) != 4 || parts[2] != "issues" {
		return false
	}
	repo := parts[0] + "/" + parts[1]
	number, err := strconv.Atoi(parts[3])
	return err == nil && number > 0 && strconv.Itoa(number) == parts[3] &&
		repo == strings.ToLower(repo) && ValidGitHubRepository(repo)
}

func ReservedSource(value string) bool {
	return strings.HasPrefix(value, "core:")
}

func ValidSource(value string) bool {
	return ValidAccount(value) && !strings.ContainsAny(value, ":/%") &&
		!strings.ContainsFunc(value, unicode.IsSpace)
}

func ValidAccount(value string) bool {
	return value != "" && len(value) <= 2048 && utf8.ValidString(value) &&
		strings.TrimSpace(value) == value && !strings.Contains(value, ",") &&
		!strings.ContainsFunc(value, unicode.IsControl)
}

func ValidIdentifier(value string) bool {
	return identifier.MatchString(value)
}

func ValidToken(token string) bool {
	return len(token) >= 32 && !strings.ContainsFunc(token, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	})
}
