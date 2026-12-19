package recordingtest

import (
	"os"
	"path/filepath"
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func TestSDKPinFollowsGoMod(t *testing.T) {
	root := t.TempDir()
	goMod := filepath.Join(root, "go.mod")
	const oldVersion = "v0.2.1"
	const newVersion = "v0.2.2-0.20261209000000-123456789abc"
	const requireSDK = "module github.com/zoumo/mass\n\nrequire " + testpeer.SDKModulePath + " "
	dependency := &debug.Module{Path: testpeer.SDKModulePath, Version: oldVersion}
	info := &debug.BuildInfo{Deps: []*debug.Module{dependency}}
	require.NoError(t, os.WriteFile(goMod, []byte(requireSDK+oldVersion+"\n"), 0o600))
	require.NoError(t, checkLinkedSDK(info, requiredSDKVersion(t, root)))

	require.NoError(t, os.WriteFile(goMod, []byte(requireSDK+newVersion+"\n"), 0o600))
	pin := requiredSDKVersion(t, root)
	require.Equal(t, newVersion, pin)
	require.ErrorContains(t, checkLinkedSDK(info, pin), "does not match MASS go.mod pin "+newVersion)
	dependency.Version = newVersion
	require.NoError(t, checkLinkedSDK(info, pin))
	dependency.Replace = &debug.Module{Path: "github.com/example/sdk", Version: newVersion}
	require.ErrorContains(t, checkLinkedSDK(info, pin), "unreplaced SDK module")
	require.ErrorContains(t, checkLinkedSDK(&debug.BuildInfo{}, pin), "must include SDK module")

	require.NoError(t, os.WriteFile(goMod, []byte(requireSDK+newVersion+"\nreplace "+testpeer.SDKModulePath+" => ../sdk\n"), 0o600))
	_, err := testpeer.ReadSDKVersion(goMod)
	require.ErrorContains(t, err, goMod)
	require.ErrorContains(t, err, "must not be replaced")
	require.NoError(t, os.WriteFile(goMod, []byte("module github.com/zoumo/mass\n"), 0o600))
	_, err = testpeer.ReadSDKVersion(goMod)
	require.ErrorContains(t, err, goMod)
	require.ErrorContains(t, err, "missing require")
	require.NoError(t, os.WriteFile(goMod, []byte(requireSDK+"invalid-version\n"), 0o600))
	_, err = testpeer.ReadSDKVersion(goMod)
	require.ErrorContains(t, err, goMod)
	require.ErrorContains(t, err, "parse MASS SDK pin")
}
