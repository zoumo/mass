package recordingtest

import (
	"fmt"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/mod/module"

	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

const (
	// ClaudeRecordingSDKVersion is the immutable provenance of the active Claude fixtures.
	ClaudeRecordingSDKVersion = "v0.0.0-20261113030733-09d4ddf1ff20"
	// RecordingSDKVersion is the immutable provenance of checked-in fixtures.
	RecordingSDKVersion = "v0.0.0-20261105065348-5edf8b62e963"
	// ClaudeRecordingTestifyVersion identifies the tool that captured the active Claude fixtures.
	ClaudeRecordingTestifyVersion = "v0.2.1"
	// RecordingTestifyVersion is the immutable provenance of checked-in fixtures.
	RecordingTestifyVersion = "v0.0.0-20261105165039-e4799fe3484c"
)

// replayExecutionIndexSchemaVersion is the execution index layout written by
// the pinned Replay library.
const replayExecutionIndexSchemaVersion = 7

func massRoot() (string, error) {
	_, source, _, ok := runtime.Caller(0)
	if !ok || !filepath.IsAbs(source) {
		return "", fmt.Errorf("cannot locate MASS go.mod from recordingtest source %q", source)
	}
	return filepath.Join(filepath.Dir(source), "..", "..", "..", ".."), nil
}

func requiredSDKVersion(t *testing.T, root string) string {
	t.Helper()
	version, err := testpeer.ReadSDKVersion(filepath.Join(root, "go.mod"))
	require.NoError(t, err)
	return version
}

func checkLinkedSDK(info *debug.BuildInfo, version string) error {
	sdk := &info.Main
	if sdk.Path != testpeer.SDKModulePath {
		for _, dependency := range info.Deps {
			if dependency.Path == testpeer.SDKModulePath {
				sdk = dependency
				break
			}
		}
	}
	if sdk.Path != testpeer.SDKModulePath {
		return fmt.Errorf("build info must include SDK module %s", testpeer.SDKModulePath)
	}
	if sdk.Replace != nil {
		return fmt.Errorf("build info requires an unreplaced SDK module %s", testpeer.SDKModulePath)
	}
	if sdk.Version != version {
		return fmt.Errorf("SDK version %s does not match MASS go.mod pin %s", sdk.Version, version)
	}
	return nil
}

func currentSDKRevision(version string) string {
	revision, err := module.PseudoVersionRev(version)
	if err != nil {
		return version
	}
	return revision
}
