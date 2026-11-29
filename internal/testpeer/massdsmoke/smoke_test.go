package massdsmoke

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSmokeRejectsInvalidCandidate(t *testing.T) {
	opts := Options{Candidate: "relative/massd", Provider: "codex", Timeout: time.Second}
	result := Run(t.Context(), opts, true)
	require.Equal(t, configuration, result.Status)
	require.Equal(t, configuration, result.Stages["preflight"].Status)
	require.Equal(t, notExecuted, result.Stages["daemon"].Status)
}
