package replay_test

import (
	"testing"

	"github.com/zoumo/mass/internal/recordingtest"
)

func TestCodexBasicReplay(t *testing.T) {
	recordingtest.RunCodexBasicReplay(t)
}

func TestCodexPermissionReplay(t *testing.T) {
	recordingtest.RunCodexPermissionReplay(t)
}
