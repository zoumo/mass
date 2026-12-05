package runtime

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSDKOpenOptionsCopiesExplicitTools(t *testing.T) {
	spec := SessionSpec{Tools: &ToolOptions{Elicitation: Bool(false), RestrictLocal: Bool(true), DisableSubagents: Bool(true)}}
	tools := spec.SDKOpenOptions().Tools
	require.False(t, tools.ElicitationEnabled())
	require.True(t, tools.RestrictLocal)
	require.True(t, tools.DisableSubagents)
	*tools.Elicitation = true
	require.False(t, *spec.Tools.Elicitation)

	defaults := (SessionSpec{}).SDKOpenOptions().Tools
	require.Nil(t, defaults.Elicitation)
	require.False(t, defaults.RestrictLocal)
	require.False(t, defaults.DisableSubagents)
}
