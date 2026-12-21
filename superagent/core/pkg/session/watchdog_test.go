package session

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseWatchdogAssessment(t *testing.T) {
	assessment, err := ParseWatchdogAssessment(`{"outcome":"normal_waiting","judgment":"waiting","recommendation":"continue"}`)
	require.NoError(t, err)
	require.Equal(t, "normal_waiting", assessment.Outcome)
	require.EqualError(t, func() error {
		_, err := ParseWatchdogAssessment(`{"outcome":"unknown","judgment":"x","recommendation":"y"}`)
		return err
	}(), ErrInvalidWatchdogOutput.Error())
}
