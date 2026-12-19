//go:build e2e

package recording_test

import (
	"testing"

	"github.com/zoumo/mass/superagent/integration/testsupport/recordingtest"
)

func TestRecordCodexBasic(t *testing.T) {
	recordingtest.RunRecordCodexBasic(t)
}

func TestRecordCodexPermission(t *testing.T) {
	recordingtest.RunRecordCodexPermission(t)
}

func TestRecordClaudeBasic(t *testing.T) {
	recordingtest.RunRecordClaudeBasic(t)
}

func TestRecordClaudePermission(t *testing.T) {
	recordingtest.RunRecordClaudePermission(t)
}

func TestRecordBehavior(t *testing.T) { recordingtest.RunRecordBehavior(t) }
