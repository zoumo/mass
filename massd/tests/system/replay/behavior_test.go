package replay_test

import (
	"testing"

	"github.com/zoumo/mass/massd/tests/testsupport/recordingtest"
)

func TestBehaviorCoverage(t *testing.T) { recordingtest.RunBehaviorCoverage(t) }
func TestBehaviorReplay(t *testing.T)   { recordingtest.RunBehaviorReplay(t) }

func TestBehaviorClaudeOrdinaryHistory(t *testing.T) {
	recordingtest.RunBehaviorClaudeOrdinaryHistory(t)
}
