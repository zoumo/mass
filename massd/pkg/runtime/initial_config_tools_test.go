package runtime

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSDKOpenOptionsCopiesExplicitTools(t *testing.T) {
	spec := SessionSpec{Tools: &ToolOptions{Elicitation: Bool(false), RestrictLocal: Bool(true)}}
	tools := spec.SDKOpenOptions().Tools
	require.False(t, tools.ElicitationEnabled())
	require.True(t, tools.RestrictLocal)
	*tools.Elicitation = true
	require.False(t, *spec.Tools.Elicitation)

	defaults := (SessionSpec{}).SDKOpenOptions().Tools
	require.Nil(t, defaults.Elicitation)
	require.False(t, defaults.RestrictLocal)
}
