package testpeer

import (
	"os"
	"path/filepath"
)

func ShortFixtureRoot(tempDir, prefix string) (string, error) {
	base, err := filepath.EvalSymlinks(tempDir)
	if err != nil {
		return "", err
	}
	if len(base) > 58 {
		base, err = filepath.EvalSymlinks("/tmp")
		if err != nil {
			return "", err
		}
	}
	return os.MkdirTemp(base, prefix)
}
