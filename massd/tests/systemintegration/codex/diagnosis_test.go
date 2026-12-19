package codex_test

import (
	"os"
	"testing"

	"github.com/zoumo/mass/superagent/integration/testsupport/recordingtest"
)

func TestRecordingDiagnosticCodexMassSmoke(t *testing.T) {
	if os.Getenv("MASS_DIAGNOSE_CODEX_MASS") != "1" {
		t.Skip("set MASS_DIAGNOSE_CODEX_MASS=1 for one real 60-second MASS/SDK smoke")
	}
	recordingtest.RunDiagnosticCodexMassSmoke(t)
}
