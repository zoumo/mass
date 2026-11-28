package cua

import (
	"errors"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
	"syscall"
)

type computer struct {
	id    string
	url   *url.URL
	token string
}

var machineIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{6,62}[a-z0-9]$`)

func readToken(path string) (string, error) {
	// Check the open file so replacing the configured path cannot change what we read.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", errors.New("cannot open the credential file")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return "", errors.New("credential file must be a regular file with owner-only permissions")
	}
	const maxTokenBytes = 4096
	raw, err := io.ReadAll(io.LimitReader(file, maxTokenBytes+1))
	if err != nil || len(raw) > maxTokenBytes {
		return "", errors.New("cannot read the credential file")
	}
	token := strings.TrimSpace(string(raw))
	if token == "" || strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return "", errors.New("credential file must contain one non-empty token")
	}
	return token, nil
}
