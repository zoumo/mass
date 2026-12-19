package replay_test

import (
	"testing"

	"github.com/zoumo/mass/superagent/integration/testsupport/recordingtest"
)

func TestBehaviorCoverage(t *testing.T) { recordingtest.RunBehaviorCoverage(t) }
func TestBehaviorReplay(t *testing.T)   { recordingtest.RunBehaviorReplay(t) }
