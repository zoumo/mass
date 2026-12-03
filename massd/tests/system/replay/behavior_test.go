package replay_test

import (
	"testing"

	"github.com/zoumo/mass/internal/recordingtest"
)

func TestBehaviorCoverage(t *testing.T) { recordingtest.RunBehaviorCoverage(t) }
func TestBehaviorReplay(t *testing.T)   { recordingtest.RunBehaviorReplay(t) }
