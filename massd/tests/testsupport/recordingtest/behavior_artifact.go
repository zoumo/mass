package recordingtest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	nativeclaude "github.com/zoumo/agent-sdk-go/client/claude"
	"github.com/zoumo/agent-sdk-go/replay"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

type behaviorExport struct {
	Plan                behaviorPlan      `json:"plan"`
	SDK                 string            `json:"sdk"`
	SDKVersion          string            `json:"sdkVersion"`
	MASSSource          string            `json:"massSource"`
	RecordedAt          string            `json:"recordedAt"`
	NativeVersion       string            `json:"nativeVersion"`
	ToolSHA256          map[string]string `json:"toolSHA256"`
	Files               map[string]string `json:"files"`
	Materials           map[string]string `json:"materials"`
	Facts               behaviorFacts     `json:"facts"`
	CommandMarkerAbsent bool              `json:"commandMarkerAbsent,omitempty"`
}

const (
	codexCancelCaptureSHA         = "534bce3b24ca71bd20fffe17a41a011305615742"
	codexCancelCaptureModule      = "v0.2.1-0.20261203153843-534bce3b24ca"
	claudeEffortReceipt           = "claude-effort-observation.complete"
	originalBehaviorCaptureSHA    = "ee704257a0ee7040070c23dc859e84ca2695dc53"
	originalBehaviorCaptureModule = "v0.2.1-0.20261203121440-ee704257a0ee"
	claudeRecaptureSHA            = "3726a68369f0981824a10e5bf3c9ce6aafd9a5a1"
	claudeRecaptureModule         = "v0.2.1-0.20261203143440-3726a68369f0"

	codexApprovalHistoryCaptureSHA    = "c264562909787e3011949b90181b7b13bfc03d74"
	codexApprovalHistoryCaptureModule = "v0.2.1-0.20261203161528-c26456290978"
)

func behaviorPhases(plan behaviorPlan) []string {
	if plan.Case == "history.read-main-messages" {
		return []string{"open", "load"}
	}
	if plan.Provider == "claude" {
		switch plan.Case {
		case "session.resume-with-context":
			return []string{"open", "resume"}
		case "config.replace-system-instruction-at-resume":
			return []string{"open", "resume", "restore"}
		}
	}
	return []string{"open"}
}

func claudeBehaviorHistoryFile(phase string) string {
	if phase == "restore" {
		return "claude-history-restore.jsonl"
	}
	return "claude-history.jsonl"
}

func behaviorCaptureRevision(provider, version, pin string) string {
	switch version {
	case originalBehaviorCaptureModule:
		if provider == "claude" || provider == "codex" {
			return originalBehaviorCaptureSHA
		}
	case claudeRecaptureModule:
		if provider == "claude" {
			return claudeRecaptureSHA
		}
	case codexCancelCaptureModule:
		if provider == "codex" {
			return codexCancelCaptureSHA
		}
	case codexApprovalHistoryCaptureModule:
		if provider == "codex" {
			return codexApprovalHistoryCaptureSHA
		}
	default:
		if version == pin {
			return currentSDKRevision(pin)
		}
	}
	return ""
}

func matchesBehaviorCaptureSDK(provider, revision, version, pin string) bool {
	return revision != "" && revision == behaviorCaptureRevision(provider, version, pin)
}

func RunRecordBehavior(t *testing.T) {
	if os.Getenv("MASS_RECORD") != "1" {
		t.Skip("set MASS_RECORD=1 to enable native recording")
	}
	if os.Getenv("MASS_BEHAVIOR_CASE") == "" {
		t.Skip("set MASS_BEHAVIOR_CASE to select the behavior recording")
	}
	selection := behaviorFromEnvironment(t)
	output := os.Getenv("MASS_BEHAVIOR_OUTPUT")
	require.True(t, filepath.IsAbs(output), "set MASS_BEHAVIOR_OUTPUT to a new absolute export path")
	_, err := os.Lstat(output)
	require.ErrorIs(t, err, os.ErrNotExist)
	scratch, err := os.MkdirTemp("/var/tmp", "mass-behavior-") //nolint:usetesting // Preserve private capture diagnostics after a failure.
	require.NoError(t, err)
	t.Logf("behavior %s/%s scratch %s", selection.Provider, selection.BehaviorRef, scratch)
	h := newHarness(t)
	h.reserveDiagnostic(selection.Provider, scratch)
	diagnosis := h.preflight(selection.Provider)

	plan := behaviorPlan{BehaviorIdentity: selection.BehaviorIdentity, Project: filepath.Join(scratch, "project"), Model: diagnosis.Model}
	validateBehaviorConfig(t, &plan)
	require.NoError(t, makePrivateDir(plan.Project))
	plan.Project, err = filepath.EvalSymlinks(plan.Project)
	require.NoError(t, err)
	setupBehaviorProject(t, plan)
	mcpSeal := startBehaviorMCP(t, h, scratch, &plan)
	h.diagnostic.phase("prepare-consumer-plans")
	recordings := make(map[string]string)
	programs := make(map[string]string)
	nativeStore := filepath.Join(scratch, "config")
	var env map[string]string
	for _, phase := range behaviorPhases(plan) {
		session := filepath.Join(scratch, "record-"+phase)
		planPath := filepath.Join(scratch, "plan-"+phase+".json")
		consumer := map[string]any{
			"version": 1, "agentType": selection.Provider, "caseId": selection.Case,
			"driverProfile": "consumer", "project": plan.Project, "model": plan.Model, "cliVersion": diagnosis.Version,
			"consumerBehavior": plan.BehaviorIdentity, "consumerPhase": phase,
		}
		writeJSON(t, planPath, consumer)
		route := h.prepare(replay.PrepareOptions{FixtureDir: session, Plan: planPath}, "record", "")
		if phase == "open" {
			env = maps.Clone(route.Env)
		}
		native := writeBehaviorNative(h, plan, diagnosis.Executable, scratch, nativeStore, phase)
		action := "record"
		if plan.Provider == "claude" {
			action = "record-claude"
		}
		if plan.observesClaudeEffort() {
			action = "record-claude-effort"
		}
		programs[phase] = h.recordLauncherWithAction(filepath.Join(scratch, "capture-"+phase), session, native, action)
		recordings[phase] = session
	}
	require.NoError(t, makePrivateDir(nativeStore))
	if plan.Provider == "claude" {
		env["CLAUDE_CONFIG_DIR"] = nativeStore
		env["ENABLE_TOOL_SEARCH"] = "false"
	}
	t.Cleanup(func() {
		for _, name := range []string{"auth.json", ".credentials.json"} {
			if err := os.Remove(filepath.Join(nativeStore, name)); err != nil && !os.IsNotExist(err) {
				t.Errorf("clean private recording credential copy: %v", err)
			}
		}
	})
	ctx, cancel := h.flowContext(3 * time.Minute)
	defer cancel()
	var driver *behaviorDriver
	driver = newBehaviorDriver(h, ctx, plan, scratch, env, diagnosis.Version, programs, func(phase string) {
		h.diagnostic.phase("product-" + phase)
		if plan.Provider == "claude" && phase != "open" && len(recordings) > 1 {
			id := driver.facts.SessionID
			source, err := nativeclaude.GetSessionInfo(ctx, id, nativeclaude.SessionInfoOptions{
				Scope: nativeclaude.SessionQueryScope{ConfigDir: nativeStore, ProjectDir: plan.Project},
			})
			require.NoError(t, err)
			require.Equal(t, "complete", source.Coverage.Status)
			require.NotNil(t, source.Info)
			require.Equal(t, id, source.Info.SessionID)
			require.NotNil(t, source.Info.Cwd)
			require.True(t, sameNativePath(plan.Project, *source.Info.Cwd))
			copyBehaviorFile(t, source.Info.Path, filepath.Join(scratch, claudeBehaviorHistoryFile(phase)))
		}
	})
	observed := driver.run()
	mcpSeal()
	verifyRecordedFileEffects(t, plan)
	h.diagnostic.phase("consumer-export")
	require.NoError(t, makePrivateDir(filepath.Dir(output)))
	stage, err := os.MkdirTemp(filepath.Dir(output), ".mass-behavior-export-") //nolint:usetesting // The staged export and destination share a filesystem.
	require.NoError(t, err)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("unpublished export retained at %s", stage)
		}
	})
	materials := make(map[string]string)
	for _, phase := range behaviorPhases(plan) {
		session := recordings[phase]
		h.verifyRecordingSession(session, diagnosis.Version)
		material := filepath.Join(stage, phase)
		h.export(session, material)
		fixture, err := replay.Open(session)
		require.NoError(t, err)
		require.NotNil(t, fixture.Current)
		materials[phase] = fixture.Current.ID
		copyBehaviorFile(t, filepath.Join(scratch, "native-"+phase+".json"), filepath.Join(stage, "native-"+phase+".json"))
		if plan.Provider == "claude" && phase != "open" {
			history := claudeBehaviorHistoryFile(phase)
			copyBehaviorFile(t, filepath.Join(scratch, history), filepath.Join(stage, history))
		}
	}
	if plan.MCP != nil {
		for _, name := range []string{"mcp-call.jsonl", "mcp-cleanup.json"} {
			copyBehaviorFile(t, filepath.Join(scratch, name), filepath.Join(stage, name))
		}
	}
	if plan.Provider == "codex" && plan.Case == "tools.use-file-tool" {
		copyBehaviorFile(t, filepath.Join(plan.Project, behaviorFileTarget), filepath.Join(stage, behaviorFileTarget))
	}
	if plan.Provider == "codex" && plan.Case == allowCommandKey {
		copyBehaviorFile(t, filepath.Join(scratch, "mass-behavior-write.txt"), filepath.Join(stage, "mass-behavior-write.txt"))
	}
	index := behaviorExport{
		Plan: plan, SDK: behaviorCaptureRevision(plan.Provider, h.sdkVersion, h.sdkVersion), SDKVersion: h.sdkVersion, MASSSource: h.command("git", "rev-parse", "HEAD"),
		RecordedAt: time.Now().UTC().Format(time.RFC3339Nano), NativeVersion: diagnosis.Version, Materials: materials,
		ToolSHA256: map[string]string{"massd": hashFile(t, h.daemon), "replayPeer": hashFile(t, h.peer), "native": diagnosis.SHA256},
		Facts:      observed, CommandMarkerAbsent: plan.Case == cancelCommandKey,
	}
	index.Files, err = hashTree(stage, "index.json")
	require.NoError(t, err)
	writeJSON(t, filepath.Join(stage, "index.json"), index)
	requireNoPersonalPaths(t, stage)
	h.diagnostic.phase("strict-offline-replay")
	t.Setenv("MASS_RECORD", "0")
	h.replayBehavior(stage, selection, filepath.Join(h.diagnostic.root, "strict-replay"))
	require.NoError(t, os.Rename(stage, output))
	h.diagnostic.report.Boundaries["testify_export_strict_replay"] = "completed"
	h.diagnostic.report.Status = "ready"
	t.Logf("exported %s with %d independently consumed native connections", output, len(materials))
}

func validateBehaviorConfig(t *testing.T, plan *behaviorPlan) {
	t.Helper()
	switch plan.Case {
	case "config.switch-model-before-input", "config.switch-model-between-turns":
		plan.OtherModel = os.Getenv("MASS_RECORD_OTHER_MODEL")
		require.NotEmpty(t, plan.OtherModel, "set MASS_RECORD_OTHER_MODEL to the second native model")
		require.NotEqual(t, plan.Model, plan.OtherModel)
	case "config.select-effort-at-open", "config.switch-effort-between-turns":
		plan.Effort = os.Getenv("MASS_RECORD_EFFORT")
		require.NotEmpty(t, plan.Effort, "set MASS_RECORD_EFFORT to the initial native effort")
		if plan.Case == "config.switch-effort-between-turns" {
			plan.OtherEffort = os.Getenv("MASS_RECORD_OTHER_EFFORT")
			require.NotEmpty(t, plan.OtherEffort, "set MASS_RECORD_OTHER_EFFORT to the second native effort")
			require.NotEqual(t, plan.Effort, plan.OtherEffort)
		}
	}
}

func setupBehaviorProject(t *testing.T, plan behaviorPlan) {
	t.Helper()
	if plan.Case == "tools.use-file-tool" {
		value := behaviorFileMarker
		if plan.Provider == "codex" {
			value = strings.ToLower(value)
		}
		require.NoError(t, os.WriteFile(filepath.Join(plan.Project, behaviorFileSource), []byte(value), 0o600))
	}
	if plan.Provider == "claude" && strings.HasPrefix(plan.Case, "decision.") {
		dir := filepath.Join(plan.Project, ".claude")
		require.NoError(t, makePrivateDir(dir))
		writeJSON(t, filepath.Join(dir, "settings.json"), map[string]any{
			"permissions": map[string]any{"ask": []string{"Bash", "Write", "Edit"}},
			"sandbox":     map[string]any{"autoAllowBashIfSandboxed": false},
		})
	}
}

func verifyRecordedFileEffects(t *testing.T, plan behaviorPlan) {
	t.Helper()
	if !strings.HasPrefix(plan.Case, "decision.") {
		return
	}
	path := filepath.Join(filepath.Dir(plan.Project), "mass-behavior-write.txt")
	data, err := os.ReadFile(path)
	if strings.HasPrefix(plan.Case, "decision.deny") || plan.Case == cancelCommandKey {
		require.ErrorIs(t, err, os.ErrNotExist)
	} else {
		require.NoError(t, err)
		require.Equal(t, "CASE_OK_991", strings.TrimSpace(string(data)))
	}
}

func writeBehaviorNative(h *harness, plan behaviorPlan, cli, scratch, nativeStore, phase string) string {
	h.t.Helper()
	path := filepath.Join(scratch, "native-launcher-"+phase)
	observe := filepath.Join(scratch, "native-"+phase+".json")
	var prefix, arguments string
	if plan.Provider == "claude" {
		// The SDK owns the private recording environment. Persist only its
		// isolated Claude store between the processes of this product case.
		prefix = "if [ -f \"$CLAUDE_CONFIG_DIR/.credentials.json\" ] && [ ! -f " + quote(filepath.Join(nativeStore, ".credentials.json")) + " ]; then cp \"$CLAUDE_CONFIG_DIR/.credentials.json\" " + quote(nativeStore) + " || exit 1; fi\n" +
			"export CLAUDE_CONFIG_DIR=" + quote(nativeStore) + " ENABLE_TOOL_SEARCH=false\n"
	} else {
		if plan.Case == "history.read-main-messages" {
			prefix = "for file in auth.json config.toml; do if [ -f \"$CODEX_HOME/$file\" ] && [ ! -f " + quote(nativeStore) + "/\"$file\" ]; then cp \"$CODEX_HOME/$file\" " + quote(nativeStore) + " || exit 1; fi; done\n" +
				"export CODEX_HOME=" + quote(nativeStore) + "\n"
		}
		if plan.Variant == "streamable-http" && plan.MCP != nil {
			// The controlled HTTP server is always on loopback.
			prefix += "export NO_PROXY=\"127.0.0.1,localhost${NO_PROXY:+,$NO_PROXY}\" no_proxy=\"127.0.0.1,localhost${no_proxy:+,$no_proxy}\"\n"
		}
		_, arguments = codexRecordingConfig(h.t)
		arguments += " -c 'project_root_markers=[]' -c 'project_doc_max_bytes=0'"
	}
	command := "exec " + quote(h.peer) + " launch-native " + quote(observe) + " " + quote(cli) + arguments + " \"$@\"\n"
	script := "#!/bin/sh\n" + prefix + "cd " + quote(plan.Project) + " || exit 1\n" + command
	require.NoError(h.t, os.WriteFile(path, []byte(script), 0o700))
	return path
}

func newBehaviorDriver(h *harness, ctx context.Context, plan behaviorPlan, scratch string, env map[string]string, version string,
	programs map[string]string, setup func(string),
) *behaviorDriver {
	h.t.Helper()
	executable := filepath.Join(scratch, "agent")
	choice := filepath.Join(scratch, "phase")
	probe := ""
	if plan.Provider == "claude" {
		probe = "if [ \"$1\" = \"--version\" ]; then printf '%s\\n' " + quote(version) + "; exit 0; fi\n"
	}
	script := "#!/bin/sh\n" + probe + "IFS= read -r program < " + quote(choice) + " || exit 1\nexec \"$program\" \"$@\"\n"
	require.NoError(h.t, os.WriteFile(executable, []byte(script), 0o700))
	return &behaviorDriver{t: h.t, h: h, ctx: ctx, plan: plan, root: scratch, launcher: executable, env: env, phase: func(name string) {
		setup(name)
		if program, ok := programs[name]; ok {
			require.NoError(h.t, os.WriteFile(choice, []byte(program+"\n"), 0o600))
		}
	}}
}

func copyBehaviorFile(t *testing.T, source, target string) {
	t.Helper()
	data, err := os.ReadFile(source)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(target, data, 0o600))
}

func behaviorExportPath(t *testing.T, selection replay.BehaviorSelection) string {
	t.Helper()
	return filepath.Join(massdRoot(t), "tests", "testdata", "behavior-recordings", selection.Provider, selection.BehaviorRef.String())
}

func RunBehaviorReplay(t *testing.T) {
	require.NotEqual(t, "1", os.Getenv("MASS_RECORD"), "offline replay requires MASS_RECORD=0")
	evidence := os.Getenv("MASS_BEHAVIOR_REPLAY_EVIDENCE")
	if os.Getenv("MASS_BEHAVIOR_CASE") == "" {
		require.Empty(t, evidence, "select one exported behavior to retain offline replay evidence")
		runRegisteredBehaviorReplays(t)
		return
	}
	selection := behaviorFromEnvironment(t)
	output := os.Getenv("MASS_BEHAVIOR_OUTPUT")
	if output == "" {
		output = behaviorExportPath(t, selection)
		if _, err := os.Stat(output); os.IsNotExist(err) && selection.Case == "decision.allow-command" {
			if selection.Provider == "codex" {
				RunCodexPermissionReplay(t)
			} else {
				RunClaudePermissionReplay(t)
			}
			return
		}
	}
	require.True(t, filepath.IsAbs(output), "set MASS_BEHAVIOR_OUTPUT to the absolute exported behavior directory")
	newHarness(t).replayBehavior(output, selection, evidence)
}

func runRegisteredBehaviorReplays(t *testing.T) {
	t.Helper()
	root := filepath.Join(massdRoot(t), "tests", "testdata", "behavior-recordings")
	providers, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		t.Skip("no new behavior exports have been registered")
	}
	require.NoError(t, err)
	for _, provider := range providers {
		require.True(t, provider.IsDir(), "unexpected behavior registry entry %s", provider.Name())
		require.Contains(t, []string{"codex", "claude"}, provider.Name())
		cases, err := os.ReadDir(filepath.Join(root, provider.Name()))
		require.NoError(t, err)
		for _, entry := range cases {
			require.True(t, entry.IsDir(), "unexpected behavior registry entry %s", entry.Name())
			selection, err := massBehavior(provider.Name(), entry.Name(), "")
			require.NoError(t, err)
			require.Equal(t, selection.BehaviorRef.String(), entry.Name())
			t.Run(selection.Provider+"/"+entry.Name(), func(t *testing.T) {
				newHarness(t).replayBehavior(behaviorExportPath(t, selection), selection, "")
			})
		}
	}
}

func (h *harness) replayBehavior(root string, selection replay.BehaviorSelection, evidence string) {
	t := h.t
	t.Helper()
	var index behaviorExport
	readJSON(t, filepath.Join(root, "index.json"), &index)
	require.True(t, replay.MatchesRecordedBehavior(selection, index.Plan.BehaviorIdentity), "recorded behavior or variant does not match")
	validateBehaviorMCP(t, index.Plan)
	require.True(t, matchesBehaviorCaptureSDK(selection.Provider, index.SDK, index.SDKVersion, h.sdkVersion),
		"unverified capture SDK %s @ %s for %s", index.SDKVersion, index.SDK, selection.Provider)
	require.Equal(t, index.Plan.Case == cancelCommandKey, index.CommandMarkerAbsent)
	require.NotEmpty(t, index.NativeVersion)
	require.True(t, isHexDigest(index.MASSSource, 40))
	for _, tool := range []string{"massd", "replayPeer", "native"} {
		require.True(t, isSHA256(index.ToolSHA256[tool]), "invalid %s identity", tool)
	}
	hashes, err := hashTree(root, "index.json")
	require.NoError(t, err)
	require.Equal(t, index.Files, hashes, "export hash mismatch")
	requireNoPersonalPaths(t, root)
	if index.Plan.MCP != nil {
		validateMCPCalls(t, filepath.Join(root, "mcp-call.jsonl"), index.Plan)
		var cleanup mcpCleanup
		readJSON(t, filepath.Join(root, "mcp-cleanup.json"), &cleanup)
		require.Equal(t, mcpCleanup{Transport: index.Plan.Variant, Closed: true}, cleanup)
	}
	if index.Plan.Provider == "codex" && index.Plan.Case == "tools.use-file-tool" {
		value, err := os.ReadFile(filepath.Join(root, behaviorFileTarget))
		require.NoError(t, err)
		require.Equal(t, behaviorFileMarker, string(value))
	}
	if index.Plan.Provider == "codex" && index.Plan.Case == allowCommandKey {
		value, err := os.ReadFile(filepath.Join(root, "mass-behavior-write.txt"))
		require.NoError(t, err)
		require.Equal(t, allowCommandMarker, string(value))
	}
	scratch := t.TempDir()
	plan := index.Plan
	sessions := make(map[string]string)
	programs := make(map[string]string)
	phases := behaviorPhases(plan)
	require.Equal(t, slices.Sorted(slices.Values(phases)), slices.Sorted(maps.Keys(index.Materials)))
	var env map[string]string
	for _, phase := range phases {
		material := filepath.Join(root, phase)
		var manifest struct{ ProxyVersion string }
		readJSON(t, filepath.Join(material, "manifest.json"), &manifest)
		require.Equal(t, index.SDKVersion, manifest.ProxyVersion, "recorded SDK differs from the native material's proxy version")
		verifyBehaviorNative(t, material, filepath.Join(root, "native-"+phase+".json"), index, phase)
		var original struct {
			capturePlan
			Behavior replay.BehaviorIdentity `json:"consumerBehavior"`
			Phase    string                  `json:"consumerPhase"`
		}
		readJSON(t, filepath.Join(material, "plan.json"), &original)
		require.Equal(t, plan.BehaviorIdentity, original.Behavior)
		require.Equal(t, phase, original.Phase)
		require.Equal(t, plan.Project, original.Project)
		require.Equal(t, plan.Model, original.Model)
		require.Equal(t, index.NativeVersion, original.CLIVersion)
		session := filepath.Join(scratch, "replay-"+phase)
		route := h.prepare(replay.PrepareOptions{FixtureDir: session, Recording: material}, "mock", "")
		prepared, err := replay.Open(session)
		require.NoError(t, err)
		require.NotNil(t, prepared.Current)
		require.Equal(t, index.Materials[phase], prepared.Current.ID)
		if phase == "open" {
			env = maps.Clone(route.Env)
		}
		sessions[phase] = session
	}
	plan.Project, err = filepath.EvalSymlinks(scratch)
	require.NoError(t, err)
	plan.Project = filepath.Join(plan.Project, "project")
	require.NoError(t, makePrivateDir(plan.Project))
	if plan.Provider == "claude" {
		env["CLAUDE_CONFIG_DIR"] = filepath.Join(scratch, "config")
		require.NoError(t, makePrivateDir(env["CLAUDE_CONFIG_DIR"]))
	}
	var permissionReceipt string
	if plan.Provider == "codex" && strings.HasPrefix(plan.Case, "decision.") {
		permissionReceipt = filepath.Join(scratch, "permission-receipt")
	}
	legacyCodexOpen := plan.Provider == "codex" && index.SDKVersion != h.sdkVersion
	legacyCodexResume := false
	var importConfig runtime.Config
	var verifyImport func(string)
	for _, phase := range phases {
		if phase == "load" {
			if plan.Provider == "codex" {
				importConfig, verifyImport = codexReadOnlyReplay(t, filepath.Join(root, phase), plan.Project, index.Facts.SessionID)
			} else {
				var launcher string
				launcher, verifyImport = claudeReadOnlyReplay(t, sessions[phase])
				programs[phase] = launcher
			}
			continue
		}
		programs[phase] = h.behaviorMockLauncher(index.Plan, plan.Project, filepath.Join(root, phase), sessions[phase], permissionReceipt)
		if plan.Provider == "codex" {
			mode := []string{"--workspace-only"}
			if legacyCodexOpen && phase == "open" {
				require.NotEmpty(t, index.Facts.SessionID)
				mode = []string{"--behavior", index.Facts.SessionID}
				if metadata := legacyCodexResumeMetadata(t, filepath.Join(root, phase), sessions[phase], index.Facts.SessionID); metadata != "" {
					mode = append(mode, "--resume-metadata", metadata)
					legacyCodexResume = true
				}
			}
			programs[phase] = h.codexWorkspaceLauncher(sessions[phase], filepath.Join(root, phase), plan.Project, index.Plan.Project, programs[phase], mode...)
		}
		if plan.observesClaudeEffort() {
			programs[phase] = h.claudeEffortLauncher(sessions[phase], programs[phase])
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	// The adapter speaks the current SDK protocol. The recorded CLI version
	// remains in the verified index and phase plans above.
	driver := newBehaviorDriver(h, ctx, plan, scratch, env, nativeclaude.MinimumCLIVersion, programs, func(phase string) {
		if plan.Provider == "claude" && phase != "open" && len(phases) > 1 {
			installBehaviorClaudeHistory(t, filepath.Join(root, claudeBehaviorHistoryFile(phase)), env["CLAUDE_CONFIG_DIR"], index.Plan.Project, plan.Project, index.Facts.SessionID)
		}
	})
	driver.permissionReceipt = permissionReceipt
	driver.importConfig = importConfig
	driver.legacyCodexResume = legacyCodexResume
	if plan.Provider == "claude" && index.SDKVersion != h.sdkVersion {
		driver.claudeProfile = claudeCapturedInit
	}
	if plan.Provider == "claude" && plan.Case == "conversation.follow-up" {
		driver.claudeProfile = claudeVerifiedNoEcho
	}
	observed := driver.run()
	expected := index.Facts
	if driver.claudeProfile != "" && plan.Case != "history.read-main-messages" {
		expected.Messages = slices.DeleteFunc(slices.Clone(expected.Messages), func(message behaviorMessage) bool {
			return plan.Case == "session.interrupt-after-progress" && message.Role == "user" &&
				message.Text == "[Request interrupted by user for tool use]"
		})
	}
	require.Equal(t, expected, observed)
	for _, phase := range phases {
		if phase == "load" && verifyImport != nil {
			verifyImport(filepath.Join(sessions[phase], "read-only-receipt.json"))
			continue
		}
		require.NoError(t, verifyExecution(sessions[phase], filepath.Join(root, phase)), "strict replay phase %s", phase)
		if legacyCodexOpen && phase == "open" {
			if plan.Case == "session.resume-with-context" || plan.Case == "config.replace-system-instruction-at-resume" {
				t.Log("legacy Codex adapter serves additional resume metadata reads from the recorded, verified idle snapshot")
			}
		}
		if plan.observesClaudeEffort() {
			require.FileExists(t, filepath.Join(sessions[phase], claudeEffortReceipt))
		}
	}
	if evidence != "" {
		require.True(t, filepath.IsAbs(evidence), "set MASS_BEHAVIOR_REPLAY_EVIDENCE to a new absolute directory")
		require.NoError(t, os.Mkdir(evidence, 0o700))
		for _, phase := range phases {
			receipt := filepath.Join(sessions[phase], "read-only-receipt.json")
			if phase != "load" || verifyImport == nil {
				receipt = executionReceiptPath(t, sessions[phase])
			}
			copyBehaviorFile(t, receipt, filepath.Join(evidence, phase+"-receipt.json"))
		}
		copyBehaviorFile(t, filepath.Join(scratch, "original", "cleanup.json"), filepath.Join(evidence, "original-cleanup.json"))
		if plan.Case == "history.read-main-messages" {
			copyBehaviorFile(t, filepath.Join(scratch, "import", "cleanup.json"), filepath.Join(evidence, "import-cleanup.json"))
		}
	}
	t.Logf("behavior replay %s/%s verified product facts and %d complete offline native exchanges with EOF and cleanup", selection.Provider, selection.BehaviorRef, len(phases))
}

func legacyCodexResumeMetadata(t *testing.T, material, session, nativeID string) string {
	t.Helper()
	var resumeID, readID string
	var injected bool
	var resumeThread, readResult json.RawMessage
	readNativeProtocol(t, material, func(direction string, body json.RawMessage) {
		var frame struct {
			ID     json.RawMessage
			Method string
			Params struct {
				ThreadID     string
				IncludeTurns *bool
			}
			Result json.RawMessage
		}
		require.NoError(t, json.Unmarshal(body, &frame))
		id := string(frame.ID)
		if direction == "c2s" && frame.Method == "thread/resume" {
			require.Empty(t, resumeID, "legacy resume fixture has one attachment")
			require.Equal(t, nativeID, frame.Params.ThreadID)
			resumeID = id
		}
		if direction == "s2c" && resumeID != "" && id == resumeID {
			var resumed struct{ Thread json.RawMessage }
			require.NoError(t, json.Unmarshal(frame.Result, &resumed))
			resumeThread = resumed.Thread
		}
		if direction == "c2s" && resumeThread != nil && readID == "" {
			switch frame.Method {
			case "thread/inject_items":
				require.Equal(t, nativeID, frame.Params.ThreadID)
				injected = true
			case "thread/read":
				require.Equal(t, nativeID, frame.Params.ThreadID)
				require.Equal(t, new(false), frame.Params.IncludeTurns)
				readID = id
			}
		}
		if direction == "s2c" && readID != "" && id == readID {
			readResult = frame.Result
		}
	})
	if resumeID == "" {
		return ""
	}
	var observed struct{ Thread json.RawMessage }
	require.NotEmpty(t, readResult)
	require.NoError(t, json.Unmarshal(readResult, &observed))
	require.JSONEq(t, string(resumeThread), string(observed.Thread), "legacy resume and read must have identical thread metadata")
	path := filepath.Join(session, "resume-metadata.json")
	writeJSON(t, path, map[string]any{"result": readResult, "readAfterInject": injected})
	return path
}

func (h *harness) claudeEffortLauncher(session, next string) string {
	h.t.Helper()
	adapter := filepath.Join(session, "claude-replay")
	if _, err := os.Stat(adapter); errors.Is(err, os.ErrNotExist) {
		h.buildFixture(adapter, "claude-replay", "../massd/tests/testsupport/recordingtest/cmd/claudereplay")
	}
	launcher := filepath.Join(session, "observe-effort")
	script := "#!/bin/sh\nexec " + quote(adapter) + " --observe-effort " +
		quote(filepath.Join(session, claudeEffortReceipt)) + " " + quote(next) + " \"$@\"\n"
	require.NoError(h.t, os.WriteFile(launcher, []byte(script), 0o700))
	return launcher
}

func (h *harness) behaviorMockLauncher(plan behaviorPlan, project, material, session, permissionReceipt string) string {
	t := h.t
	t.Helper()
	peer := filepath.Join(session, "mock-native")
	script := "#!/bin/sh\nexec " + quote(h.peer) + " strict-mock " + quote(session) + " \"$@\"\n"
	if permissionReceipt != "" {
		script = "#!/bin/sh\nexec " + quote(h.peer) + " strict-permission-mock " + quote(session) + " " + quote(permissionReceipt) + " \"$@\"\n"
	}
	require.NoError(t, os.WriteFile(peer, []byte(script), 0o700))
	if plan.Provider != "claude" {
		return peer
	}
	var capture claudeBehaviorCapture
	readNativeProtocol(t, material, func(direction string, raw json.RawMessage) {
		capture.observe(t, direction, raw, plan.Project)
	})
	adapter := filepath.Join(session, "claude-replay")
	if _, err := os.Stat(adapter); errors.Is(err, os.ErrNotExist) {
		h.buildFixture(adapter, "claude-replay", "../massd/tests/testsupport/recordingtest/cmd/claudereplay")
	}
	program := filepath.Join(session, "claude-adapter")
	args := []string{
		adapter, "--behavior",
	}
	if plan.Case == "conversation.follow-up" {
		const recordedVersion = "2.1.293"
		initFrames := 0
		readNativeProtocol(t, material, func(direction string, raw json.RawMessage) {
			var frame struct {
				Type    string `json:"type"`
				Subtype string `json:"subtype"`
				Version string `json:"claude_code_version"`
			}
			require.NoError(t, json.Unmarshal(raw, &frame))
			if direction == "s2c" {
				require.NotEqual(t, "user", frame.Type, "the simulated no-echo profile cannot use captured user frames")
				if frame.Type == "system" && frame.Subtype == "init" {
					require.Equal(t, recordedVersion, frame.Version)
					initFrames++
				}
			}
		})
		require.Equal(t, 2, initFrames)
		require.Len(t, capture.userUUIDs, 2)
		args = append(args, "--init-version", recordedVersion, nativeclaude.MinimumCLIVersion)
	}
	if plan.Case == "decision.deny-command" {
		// The native thinking stream takes seconds and can overflow the session
		// queue before Answer if the mock delivers the entire burst at once.
		args = append(args, "--pace-permission-request", filepath.Join(material, "raw", "raw.jsonl"))
	}
	args = append(args, "--workspace", project, capture.requestCWD, capture.responseCWD, capture.initCWD,
		"--status-cwd", plan.Project,
		strings.Join(capture.userUUIDs, ","), filepath.Join(session, claudeReplayReceipt), peer,
	)
	for i := range args {
		args[i] = quote(args[i])
	}
	command := "#!/bin/sh\nexec " + strings.Join(args, " ") + " \"$@\"\n"
	require.NoError(t, os.WriteFile(program, []byte(command), 0o700))
	return program
}

func claudeReadOnlyReplay(t *testing.T, session string) (string, func(string)) {
	t.Helper()
	launcher := filepath.Join(session, "no-native-attachment")
	attempted := filepath.Join(session, "native-attachment-attempted")
	script := "#!/bin/sh\n: > " + quote(attempted) + "\nexit 1\n"
	require.NoError(t, os.WriteFile(launcher, []byte(script), 0o700))
	return launcher, func(receipt string) {
		t.Helper()
		require.NoFileExists(t, attempted)
		writeJSON(t, receipt, map[string]any{"source": "captured-local-transcript", "nativeLaunched": false})
	}
}

func readNativeProtocol(t *testing.T, material string, check func(string, json.RawMessage)) {
	t.Helper()
	file, err := os.Open(filepath.Join(material, "raw", "raw.jsonl"))
	require.NoError(t, err)
	defer file.Close()
	decoder := json.NewDecoder(file)
	for {
		var frame struct {
			Channel   string          `json:"channel"`
			Direction string          `json:"direction"`
			Wire      json.RawMessage `json:"wire"`
		}
		err := decoder.Decode(&frame)
		if errors.Is(err, io.EOF) {
			return
		}
		require.NoError(t, err)
		if frame.Channel == "protocol" {
			check(frame.Direction, frame.Wire)
		}
	}
}
