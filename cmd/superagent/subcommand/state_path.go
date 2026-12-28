package subcommand

import (
	"errors"
	"os"
	"path/filepath"
)

func resolveStatePath(path string) (string, error) {
	if _, err := os.Lstat(path); err == nil {
		return filepath.EvalSymlinks(path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	parent := filepath.Dir(path)
	if parent == path {
		return "", os.ErrNotExist
	}
	resolved, err := resolveStatePath(parent)
	return filepath.Join(resolved, filepath.Base(path)), err
}

func statePathWithin(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	return err == nil && relative != "." && filepath.IsLocal(relative)
}
