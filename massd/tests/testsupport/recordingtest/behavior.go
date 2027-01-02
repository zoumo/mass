package recordingtest

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/replay"
)

type behaviorOperation struct {
	public  string
	visible string
}

var behaviorOperations = map[string]behaviorOperation{
	"conversation.follow-up":                      {"session/prompt twice", "two ordered turns on one native ID"},
	"conversation.append-during-execution":        {"session/prompt during active progress", "second input sent to the running session"},
	"tools.use-file-tool":                         {"session/prompt with an isolated fixture file", "correlated file tool invocation and result"},
	"decision.deny-file-write":                    {"session/answer for a file write", "denial closes the original interaction and leaves the file unchanged"},
	"decision.allow-file-write":                   {"session/answer for a file write", "approval closes the original interaction and the expected file is written"},
	"decision.allow-command":                      {"session/answer for a shell command", "approval closes the original interaction and the command completes"},
	"decision.deny-command":                       {"session/answer for a shell command", "denial closes the original interaction and the command does not run"},
	"decision.cancel-command":                     {"session/answer with the offered cancel, then session/prompt", "cancellation closes the original interaction and interrupts the first turn without writing the marker, then a new turn succeeds on the same session"},
	"config.select-model-at-open":                 {"session/create with spec.config.model", "selected model and completed output"},
	"config.switch-model-before-input":            {"session/setConfig before the first prompt", "config receipt precedes input and later turns use the selected model"},
	"config.switch-model-between-turns":           {"session/setConfig between prompts", "config receipt precedes the second turn and that turn uses the selected model"},
	"config.select-effort-at-open":                {"session/create with spec.config.effort", "selected effort and completed output"},
	"config.switch-effort-between-turns":          {"session/setConfig between prompts", "config receipt precedes later input, native settings show the new effort, and the second turn completes"},
	"session.interrupt-after-progress":            {"session/cancel after observing progress", "cancel settles observed work and the session leaves the active state"},
	"session.close-and-release":                   {"session/close then session/get and session/prompt", "offline session retains its ID and rejects new input"},
	"session.stop-core":                           {"runtime/stop twice and session/prompt", "stopped runtime releases its sessions and rejects old input"},
	"history.read-main-messages":                  {"session/import into an empty data root then session/history", "same native ID delivers two ordered pairs of user and assistant messages without new input"},
	"session.resume-with-context":                 {"session/close, session/resume, then separate session/prompt", "original native ID returns the marker absent from the new input"},
	"config.append-system-instruction-at-open":    {"session/create with spec.systemPrompt", "assistant returns the marker available only in the instructions"},
	"config.replace-system-instruction-at-resume": {"session/resume with systemPrompt, then separate session/prompt", "same native ID uses the new marker and preserves the saved instructions"},
	"tools.call-external-mcp[stdio]":              {"session/create with a controlled stdio MCP server", "tool call and result share an ID and the assistant uses the returned marker"},
	"tools.call-external-mcp[streamable-http]":    {"session/create with a controlled Streamable HTTP MCP server", "tool call and result share an ID and the assistant uses the returned marker"},
}

type behaviorCoverage struct {
	Provider         string            `json:"provider"`
	Case             string            `json:"case"`
	Variant          string            `json:"variant,omitempty"`
	ContractVersion  string            `json:"contractVersion"`
	ProductOperation string            `json:"productOperation"`
	NativeChecks     []string          `json:"nativeChecks"`
	Assertions       map[string]string `json:"assertions"`
	ProductResult    string            `json:"productResult"`
	Material         string            `json:"material,omitempty"`
	ReplayStatus     string            `json:"replayStatus"`
	Gap              string            `json:"gap,omitempty"`
}

// MASS exercises its product paths even when SDK admission treats them as optional.
func supportsOperation(provider, key string) bool {
	switch key {
	case "decision.cancel-command":
		return provider == "codex"
	case "decision.deny-command":
		return provider == "claude"
	default:
		_, ok := behaviorOperations[key]
		return ok
	}
}

func massBehavior(provider, selector, variant string) (replay.BehaviorSelection, error) {
	if provider != "codex" && provider != "claude" {
		return replay.BehaviorSelection{}, errors.New("MASS behavior provider must be codex or claude")
	}
	selection, err := replay.ResolveBehavior(provider, selector, variant)
	if err != nil {
		return replay.BehaviorSelection{}, err
	}
	if !supportsOperation(provider, selection.BehaviorRef.String()) {
		return replay.BehaviorSelection{}, fmt.Errorf("%s is outside the MASS recording checklist", selection.BehaviorRef)
	}
	return selection, nil
}

func RunBehaviorCoverage(t *testing.T) {
	catalog, err := replay.BehaviorCatalog()
	require.NoError(t, err)
	var rows []behaviorCoverage
	keys := slices.Sorted(maps.Keys(behaviorOperations))
	for _, provider := range []string{"codex", "claude"} {
		for _, key := range keys {
			if !supportsOperation(provider, key) {
				continue
			}
			selected, err := massBehavior(provider, key, "")
			require.NoError(t, err)
			operation := behaviorOperations[key]
			row := behaviorCoverage{
				Provider: provider, Case: selected.Case, Variant: selected.Variant,
				ContractVersion: selected.ContractVersion, ProductOperation: operation.public, NativeChecks: selected.ProviderChecks,
				Assertions: selected.Assertions, ProductResult: operation.visible, ReplayStatus: "material-required",
				Gap: "a MASS capture and replay have not been registered for this assertion set",
			}
			if key == "decision.allow-command" {
				spec, err := selectedRecordingCase(provider, "permission")
				require.NoError(t, err)
				row.Material, row.ReplayStatus, row.Gap = spec.materialID, "fixed-replay-gate", ""
			}
			if key == "conversation.follow-up" {
				spec, err := selectedRecordingCase(provider, "basic")
				require.NoError(t, err)
				row.Material, row.Gap = spec.materialID, "the fixed basic recording covers one turn"
			}
			path := filepath.Join(behaviorExportPath(t, selected), "index.json")
			if _, err := os.Stat(path); err == nil {
				var index behaviorExport
				readJSON(t, path, &index)
				require.True(t, replay.MatchesRecordedBehavior(selected, index.Plan.BehaviorIdentity), "recorded behavior or variant does not match")
				var materials []string
				for _, phase := range slices.Sorted(maps.Keys(index.Materials)) {
					materials = append(materials, phase+"="+index.Materials[phase])
				}
				row.Material, row.ReplayStatus, row.Gap = strings.Join(materials, ", "), "registered-for-strict-replay", ""
			} else {
				require.ErrorIs(t, err, os.ErrNotExist)
			}
			rows = append(rows, row)
		}
	}
	require.Len(t, rows, 42)
	if output := os.Getenv("MASS_BEHAVIOR_COVERAGE"); output != "" {
		root, err := massRoot()
		require.NoError(t, err)
		sdkVersion := requiredSDKVersion(t, root)
		file, err := os.OpenFile(output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		require.NoError(t, err)
		require.NoError(t, writeCoverage(file, catalog, rows, sdkVersion))
		require.NoError(t, file.Close())
	}
}

func behaviorFromEnvironment(t *testing.T) replay.BehaviorSelection {
	t.Helper()
	provider, selector, variant := os.Getenv("MASS_BEHAVIOR_PROVIDER"), os.Getenv("MASS_BEHAVIOR_CASE"), os.Getenv("MASS_BEHAVIOR_VARIANT")
	require.NotEmpty(t, strings.TrimSpace(selector), "set MASS_BEHAVIOR_CASE to one behavior")
	result, err := massBehavior(provider, selector, variant)
	require.NoError(t, err)
	return result
}

func writeCoverage(out *os.File, catalog *replay.BehaviorCatalogSnapshot, rows []behaviorCoverage, sdkVersion string) error {
	var report strings.Builder
	fmt.Fprintf(&report, "# MASS behavior coverage\n\nSDK: `%s`. SDK admission: `%s` (`%s`).\n\n", sdkVersion, catalog.Admission.Version, catalog.Admission.SHA256)
	report.WriteString("| Provider | Case and variant | Contract version | MASS operation | Native facts and shared assertions | MASS result | Material | Replay status and gaps |\n")
	report.WriteString("| --- | --- | --- | --- | --- | --- | --- | --- |\n")
	escape := strings.NewReplacer("|", "\\|", "\n", " ")
	for _, row := range rows {
		key := replay.BehaviorRef{Case: row.Case, Variant: row.Variant}
		checks := slices.Clone(row.NativeChecks)
		for _, id := range slices.Sorted(maps.Keys(row.Assertions)) {
			checks = append(checks, id+": "+row.Assertions[id])
		}
		fmt.Fprintf(&report, "| %s | `%s` | %s | %s | %s | %s | %s | %s %s |\n",
			row.Provider, key, row.ContractVersion, row.ProductOperation, escape.Replace(strings.Join(checks, ". ")),
			row.ProductResult, row.Material, row.ReplayStatus, row.Gap)
	}
	_, err := out.WriteString(report.String())
	return err
}
