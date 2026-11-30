package recordingtest

import "github.com/zoumo/mass/internal/testpeer"

const (
	// RuntimeSDKVersion is written into newly recorded consumer fixtures.
	RuntimeSDKVersion = testpeer.SDKVersion
	// ClaudeRecordingSDKVersion is the immutable provenance of the active Claude fixtures.
	ClaudeRecordingSDKVersion = "v0.0.0-20261113030733-09d4ddf1ff20"
	// RecordingSDKVersion is the immutable provenance of checked-in fixtures.
	RecordingSDKVersion = "v0.0.0-20261105065348-5edf8b62e963"
	// ReplayVersion identifies the Replay library in the SDK module.
	ReplayVersion = RuntimeSDKVersion
	// Replay requires the pinned commit identity when go test omits module metadata.
	replayRevision   = "2c3040571c1afd284fac291ebc1f6fcf2636d571"
	replayCommitTime = "2026-11-30T18:10:45Z"
	// ClaudeRecordingTestifyVersion identifies the tool that captured the active Claude fixtures.
	ClaudeRecordingTestifyVersion = "v0.2.1"
	// RecordingTestifyVersion is the immutable provenance of checked-in fixtures.
	RecordingTestifyVersion = "v0.0.0-20261105165039-e4799fe3484c"
)

// replayExecutionIndexSchemaVersion is the execution index layout written by
// the pinned Replay library.
const replayExecutionIndexSchemaVersion = 7
