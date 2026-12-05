package exporter

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/exporter/mirror"
)

const fixtureCLIPauseEnv = "MASS_EXPORTER_TEST_CLI_PAUSE"

func TestExporterShutdownDistinguishesUnsentAndUnknownWrites(t *testing.T) {
	for _, kind := range []string{CardWrite, ReportWrite} {
		t.Run(kind, func(t *testing.T) {
			f := newExportProcess(t)
			state := fixtureMultica{Cards: make(map[string]*fixtureCard)}
			require.NoError(t, saveMulticaFixture(f.multicaPath, state))
			key := CandidateKey{Kind: IssueCandidate, ID: fixtureParent}
			title := "Issue " + fixtureParent
			var cardID, previousReport, wantedReport string
			if kind == ReportWrite {
				state = f.run(t)
				key = CandidateKey{Kind: TicketCandidate, ID: fixtureFirst}
				title = "Ticket one"
				cardID = fixtureByTitle(t, state, title).ID
				previousReport, wantedReport = "r2", "r3"
				const stamp = "2026-03-01T00:00:00.000000000Z"
				reports, err := json.Marshal([]mirror.Report{report("r1"), report(previousReport), report(wantedReport)})
				require.NoError(t, err)
				f.patchSource(t, "tickets", key.ID, stamp,
					fmt.Sprintf(`{"updatedAt":%q,"reports":%s}`, stamp, reports))
			}
			priorCalls := len(state.Calls)
			countWrites := func(state fixtureMultica) int {
				var count int
				for _, args := range state.Calls[priorCalls:] {
					if kind == CardWrite && args[0] == "issue" && args[1] == "create" && fixtureFlag(args, "--title") == title {
						count++
					}
					if kind == ReportWrite && args[0] == "issue" && args[1] == "comment" && args[2] == "add" && args[3] == cardID {
						count++
					}
				}
				return count
			}

			stopped := f.stopAtCLIPause(t, key, "preflight")
			require.Zero(t, countWrites(stopped))
			if kind == ReportWrite {
				assertReportNotes(t, stopped.Cards[cardID], "r1", "r2")
			} else {
				require.Empty(t, stopped.Cards)
			}
			f.checkBinding(t, key, cardID, previousReport)
			prepared, readyAt := f.readIntent(t, key)
			require.Equal(t, kind, prepared.Kind)
			require.Equal(t, IntentPrepared, prepared.Phase)
			require.Equal(t, wantedReport, prepared.ReportID)
			if kind == CardWrite {
				require.NotEmpty(t, prepared.CreateAttempt)
			}

			require.True(t, wait(t.Context(), time.Until(readyAt)))
			stopped = f.stopAtCLIPause(t, key, "receipt")
			require.Equal(t, 1, countWrites(stopped))
			written := fixtureByTitle(t, stopped, title)
			f.checkBinding(t, key, cardID, previousReport)
			prepared.Phase = IntentResultUnknown
			unknown, readyAt := f.readIntent(t, key)
			require.Equal(t, prepared, unknown)
			require.True(t, wait(t.Context(), time.Until(readyAt)))

			if kind == CardWrite {
				// An invisible receipt cannot justify another create, and must
				// not block objects that do not depend on this card.
				stopped.HideFromList = written.ID
				require.NoError(t, saveMulticaFixture(f.multicaPath, stopped))
				stopped = f.run(t, "find_card", "unconfirmed_write")
				require.Equal(t, 1, countWrites(stopped))
				other := fixtureByTitle(t, stopped, "Other Ticket")
				f.checkBinding(t, CandidateKey{Kind: TicketCandidate, ID: fixtureOther}, other.ID, "")
				stopped.HideFromList = ""
				require.NoError(t, saveMulticaFixture(f.multicaPath, stopped))
				f.retryNow(t)
			}

			recovered := f.run(t)
			require.Equal(t, 1, countWrites(recovered))
			require.Equal(t, written.ID, fixtureByTitle(t, recovered, title).ID)
			f.checkBinding(t, key, written.ID, wantedReport)
			if kind == ReportWrite {
				assertReportNotes(t, recovered.Cards[written.ID], "r1", "r2", "r3")
			}
		})
	}
}

func (f *exportProcess) stopAtCLIPause(t *testing.T, key CandidateKey, phase string) fixtureMultica {
	t.Helper()
	marker := f.multicaPath + ".paused"
	cmd := f.command(t)
	cmd.Env = append(cmd.Env, fixtureCLIPauseEnv+"="+strings.Join([]string{phase, key.Kind, key.ID}, ":"))
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	require.Eventually(t, func() bool {
		_, err := os.Stat(marker)
		return err == nil
	}, 10*time.Second, 10*time.Millisecond, "fixture never reached %s for %v", phase, key)
	require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
	select {
	case err := <-exited:
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit)
		require.Equal(t, 1, exit.ExitCode(), "%s", output.String())
	case <-time.After(10 * time.Second):
		t.Fatal("exporter did not exit after SIGTERM")
	}
	require.Contains(t, output.String(), "context canceled")
	require.NotContains(t, output.String(), f.admin)
	require.NoError(t, os.Remove(marker))
	state, err := loadMulticaFixture(f.multicaPath)
	require.NoError(t, err)
	return state
}

func (f *exportProcess) readIntent(t *testing.T, key CandidateKey) (WriteIntent, time.Time) {
	t.Helper()
	db, err := sql.Open("sqlite", f.config.StateFile)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	var intent WriteIntent
	var claim string
	var readyAt int64
	err = db.QueryRowContext(t.Context(), `
SELECT intent_kind, intent_phase, report_id, create_attempt, claim, ready_at FROM candidate WHERE kind = ? AND source_id = ?`, key.Kind, key.ID).
		Scan(&intent.Kind, &intent.Phase, &intent.ReportID, &intent.CreateAttempt, &claim, &readyAt)
	require.NoError(t, err)
	require.Empty(t, claim, "shutdown must release the claim")
	return intent, time.Unix(0, readyAt)
}

// The CLI cannot see a write's argv during config show. Use the live claim to
// arm only the preflight for the intended candidate, not startup or reads.
func pauseFixtureCLI(path, phase string) error {
	target := strings.Split(os.Getenv(fixtureCLIPauseEnv), ":")
	if len(target) != 3 || target[0] != phase {
		return nil
	}
	queuePath := filepath.Join(filepath.Dir(path), "state.sqlite")
	if _, err := os.Stat(queuePath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	db, err := sql.Open("sqlite", "file:"+queuePath+"?mode=ro")
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var armed bool
	err = db.QueryRowContext(ctx, `
SELECT EXISTS (SELECT 1 FROM candidate WHERE kind = ? AND source_id = ? AND claim <> '' AND intent_phase = ?)`,
		target[1], target[2], IntentResultUnknown).Scan(&armed)
	if err != nil || !armed {
		return err
	}
	if err := os.WriteFile(path+".paused", nil, 0o600); err != nil {
		return err
	}
	// The exporter must kill this subprocess when its context is canceled.
	time.Sleep(time.Minute)
	return errors.New("fixture did not get canceled")
}
