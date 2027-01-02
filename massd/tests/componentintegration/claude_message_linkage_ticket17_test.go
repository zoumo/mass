package componentintegration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func TestTicket17ClaudeProvenMessageLinkage(t *testing.T) {
	bin := filepath.Join(root, "ticket17-continuity-peer")
	linkFixture(t, bin, "claude-continuity")
	for _, mode := range []string{"proof", "different", "no-start", "conflict", "prior-work", "retired", "unproven", "child-first", "child", "unlinked-start", "child-start", "foreign-start", "stopped-preview", "repeated-start", "saturation"} {
		t.Run(mode, func(t *testing.T) {
			st, err := massdtest.OpenFileStores(t.TempDir(), false)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, st.Close()) })
			registry := runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"claude": claude.Factory{}})
			svc := service.NewWithOptions(
				st.Meta, st.Events, registry,
				service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
			)
			t.Cleanup(func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				assert.NoError(t, svc.Shutdown(cleanup))
			})
			h, err := transport.New(svc, withTestWriteTimeout(transport.Options{}))
			require.NoError(t, err)
			t.Cleanup(h.Shutdown)
			server := httptest.NewServer(h)
			t.Cleanup(server.Close)
			queueCapacity := 8
			if mode == "saturation" {
				queueCapacity = 128
			}
			c := fixture.NewRPCClient(t, server.URL, "", queueCapacity)
			evidence := filepath.Join(t.TempDir(), "inputs.jsonl")
			config := t.TempDir()
			_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "claude", Config: runtime.Config{"launch": map[string]any{"executable": bin, "env": testpeer.RuntimeEnv(map[string]string{"PEER_EVIDENCE": evidence, "CLAUDE_CONFIG_DIR": config})}}}})
			require.NoError(t, err)
			_, err = svc.StartRuntime(fixture.Context(t), "agent")
			require.NoError(t, err)
			cwd, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			opened, err := svc.CreateSession(fixture.Context(t), resource.Session{Metadata: resource.Metadata{Namespace: "one", Name: "linked"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: cwd}}})
			require.NoError(t, err)
			ref := resource.SessionRef{SessionID: opened.Status.SessionID}
			wireRef := resource.SessionRef{NativeID: opened.Status.NativeID}
			committedTail := func() string {
				t.Helper()
				_, committed, err := st.Events.CommittedBounds(ref.SessionID, "")
				require.NoError(t, err)
				for position := committed; position > 0; position-- {
					fact, err := st.Events.ReadCommitted(ref.SessionID, position)
					require.NoError(t, err)
					if fact.Private() {
						continue
					}
					require.True(t, events.PublicType(fact.Type()))
					require.EventuallyWithT(t, func(check *assert.CollectT) {
						page, err := svc.ListHistoryEvents(ref, store.HistoryQuery{Order: store.HistoryOrderDesc, Limit: 1})
						if assert.NoError(check, err) && assert.Len(check, page.Events, 1) {
							assert.Equal(check, fact.EventID, page.Events[0].EventID)
							assert.Equal(check, &fact.EventID, page.SyncedEventID)
						}
					}, time.Second, 10*time.Millisecond)
					return fact.EventID
				}
				t.Fatal("no public facts in committed WAL")
				return ""
			}
			fixture.PrepareClaudeSavedSession(t, config, cwd, opened.Status.NativeID)
			// One subscription spans up to 16 inputs, not one ten-second call.
			observationCtx, cancelObservation := context.WithTimeout(t.Context(), 17*10*time.Second)
			t.Cleanup(cancelObservation)
			stopOpeningDeadline := context.AfterFunc(fixture.Context(t), cancelObservation)
			observer, err := c.Subscribe(observationCtx, wireRef)
			stopOpeningDeadline()
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, observer.Close()) })
			var live []events.SessionEvent
			types := []string{"agent.message", "agent.thinking"}
			forwardingGaps := 0
			sendWith := func(text string, proven bool, submit func(*rpcwire.PromptReceipt) error) {
				t.Helper()
				workCtx := fixture.Context(t)
				// Keep each send-to-idle observation bounded even on a quiet subscription.
				stopWorkDeadline := context.AfterFunc(workCtx, cancelObservation)
				defer stopWorkDeadline()
				var receipt rpcwire.PromptReceipt
				require.NoError(t, submit(&receipt))
				require.NotEmpty(t, receipt.Submission)
				seen := 0
				sawContent := false
				for {
					e, err := observer.Next(fixture.Context(t))
					require.NoError(t, err)
					if e.Type() == "session.error" {
						fixture.RequireClaudeForwardingGap(t, e)
						forwardingGaps++
					}
					if e.Type() == "agent.message" || e.Type() == "agent.thinking" || e.Type() == "agent.message_chunk" || e.Type() == "agent.thinking_chunk" {
						if meta, ok := e.Meta["claude"].(map[string]any); ok && meta["origin"] == "recovery" {
							require.Equal(t, "linkage-no-start", text)
							require.Equal(t, fixture.ScopedItemID(opened.Status.NativeID, "retained::last:0"), e.ItemID)
							live = append(live, e)
							continue
						}
						sawContent = true
						if strings.HasPrefix(text, "linkage-") {
							seen++
							meta := e.Meta["claude"].(map[string]any)
							// Identity comes from the SDK's native response/block coordinates.
							// Native UUIDs remain evidence; MASS must not add submission attribution.
							require.NotEmpty(t, meta["responseId"])
							item := fmt.Sprint(meta["responseId"]) + ":" + fmt.Sprint(meta["blockIndex"])
							if parent, ok := meta["parentToolUseId"].(string); ok && parent != "" {
								item = parent + ":" + item
							}
							require.NotEmpty(t, e.ItemID)
							switch payload := e.Payload().(type) {
							case events.MessageChunk:
								assert.Equal(t, item, payload.MessageID)
							case events.ThinkingChunk:
								assert.Equal(t, item, payload.MessageID)
							default:
								assert.Equal(t, fixture.ScopedItemID(opened.Status.NativeID, item), e.ItemID)
							}
							assert.NotContains(t, meta, "submission")
							assert.NotContains(t, meta, "attribution")
							require.NotContains(t, meta, "raw")
							if e.Native != nil {
								var raw map[string]any
								require.NoError(t, json.Unmarshal(e.Native.Raw, &raw))
								if raw["type"] == "assistant" {
									assert.Equal(t, meta["responseId"], raw["message"].(map[string]any)["id"])
									assert.Equal(t, fmt.Sprint(meta["blockIndex"]), fmt.Sprint(raw["message"].(map[string]any)["content"].([]any)[0].(map[string]any)["apiBlockIndex"]))
								}
							}
						}
						assert.Equal(t, events.Source{}, e.Source())
						if e.Type() == "agent.message" || e.Type() == "agent.thinking" {
							live = append(live, e)
						}
					}
					if p, ok := e.Payload().(events.StateUpdate); ok && p.State == events.Idle && sawContent {
						break
					}
				}
				require.LessOrEqual(t, forwardingGaps, 1)
				if strings.HasPrefix(text, "linkage-") {
					if text == "linkage-saturation" {
						assert.Equal(t, 32, seen, "all native facts survive repeated response identities")
					} else if proven {
						assert.Equal(t, 4, seen, "both previews and complete thinking/text retain SDK block identity")
					} else {
						assert.GreaterOrEqual(t, seen, 2)
					}
				}
			}
			send := func(text string, proven bool) {
				sendWith(text, proven, func(receipt *rpcwire.PromptReceipt) error {
					result, err := c.SendPromptV7(fixture.Context(t), wireRef, (runtime.PromptInput{Content: []events.ContentBlock{events.Text(text)}}).WithID(), nil)
					*receipt = result
					return err
				})
			}
			send("warmup", false)
			// A second known work makes prior-work conflicts independent of
			// the first submission's special no-UUID native contract.
			send("warmup-again", false)
			if mode == "foreign-start" {
				require.NotEmpty(t, live)
				var before store.HistoryPage
				require.Eventually(t, func() bool {
					var err error
					before, err = svc.ListHistoryEvents(ref, store.HistoryQuery{Types: types})
					return err == nil && len(before.Events) > 0 && live[len(live)-1].EventID == before.Events[len(before.Events)-1].EventID
				}, time.Second, 10*time.Millisecond)
				_, err = svc.SendPrompt(fixture.Context(t), ref, runtime.Input{Content: []events.ContentBlock{events.Text("linkage-" + mode)}})
				require.NoError(t, err)
				requireReleasedAfterExit(t, svc, ref, "agent", "running")
				tail := committedTail()
				var after store.HistoryPage
				require.Eventually(t, func() bool {
					after, err = svc.ListHistoryEvents(ref, store.HistoryQuery{Types: types})
					return err == nil && after.SyncedEventID != nil && *after.SyncedEventID == tail
				}, time.Second, 10*time.Millisecond)
				require.Equal(t, before.Events, after.Events)
				data, err := os.ReadFile(evidence)
				require.NoError(t, err)
				for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
					var input struct {
						PID int `json:"pid"`
					}
					require.NoError(t, json.Unmarshal([]byte(line), &input))
					require.Eventually(t, func() bool { return errors.Is(syscall.Kill(input.PID, 0), syscall.ESRCH) }, 5*time.Second, 10*time.Millisecond)
				}
				return
			}
			send("linkage-"+mode, mode == "proof" || mode == "stopped-preview")
			if mode == "saturation" {
				// Public terminal observations pace the native flow without
				// intentionally overflowing the independent delivery queue.
				for range 8 {
					send("linkage-saturation", false)
				}
				// No unretained ID may acquire proof after saturation, even
				// through a later linked start or a new admitted work.
				send("linkage-proof", false)
				send("linkage-explicit", false)
				send("linkage-unproven", false)
				send("linkage-retired", false)
				send("linkage-repeated-start", false)
			}
			if mode == "proof" {
				send("linkage-proof", true)
				require.NoError(t, fixture.DiscardResult(c.CloseSessionV7(fixture.Context(t), wireRef, nil)))
				// Same native ID on a new owned process cannot inherit old proof.
				sendWith("linkage-no-start", false, func(receipt *rpcwire.PromptReceipt) error {
					if _, err := c.ResumeSessionV7(fixture.Context(t), wireRef, resource.SessionResumeV7{}); err != nil {
						return err
					}
					result, err := c.SendPromptV7(fixture.Context(t), wireRef, (runtime.PromptInput{Content: []events.ContentBlock{events.Text("linkage-no-start")}}).WithID(), nil)
					*receipt = result
					return err
				})
			}
			require.NotEmpty(t, live)
			lastID := live[len(live)-1].EventID
			var history []events.SessionEvent
			require.NoError(t, fixture.DiscardResult(c.CloseSessionV7(fixture.Context(t), wireRef, nil)))
			tail := committedTail()
			query := store.HistoryQuery{Types: types, Limit: 7}
			var page store.HistoryPage
			require.NoError(t, fixture.SaveResult(&page)(c.HistoryV7(fixture.Context(t), wireRef, query)))
			for {
				require.Equal(t, &tail, page.SyncedEventID)
				history = append(history, page.Events...)
				require.LessOrEqual(t, len(history), len(live))
				if page.Next == "" {
					break
				}
				require.NotEmpty(t, page.Events)
				require.NotEqual(t, query.After, page.Next)
				query.After = page.Next
				page = store.HistoryPage{}
				require.NoError(t, fixture.SaveResult(&page)(c.HistoryV7(fixture.Context(t), wireRef, query)))
			}
			require.Len(t, history, len(live))
			require.Equal(t, lastID, history[len(history)-1].EventID)
			for i, e := range history {
				assert.Equal(t, live[i].EventID, e.EventID)
				assert.Equal(t, live[i].Meta, e.Meta, "no terminal backfill; exact raw provenance persisted")
				assert.Equal(t, live[i].Payload(), e.Payload())
			}
			_, err = svc.StopRuntime(fixture.Context(t), "agent")
			require.NoError(t, err)
			data, err := os.ReadFile(evidence)
			require.NoError(t, err)
			for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
				var input struct {
					PID int `json:"pid"`
				}
				require.NoError(t, json.Unmarshal([]byte(line), &input))
				require.ErrorIs(t, syscall.Kill(input.PID, 0), syscall.ESRCH, "owned peer must have exited")
			}
			t.Log("PASS owned native peers exited; subscription/history retained identical facts")
		})
	}
}
