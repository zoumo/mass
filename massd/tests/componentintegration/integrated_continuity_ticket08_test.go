package componentintegration_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func TestTicket08ContinuousInputWithApproval(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		t.Run(kind, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "continuity-peer")
			linkFixture(t, bin, "ticket08-continuity-peer")
			binary, err := os.ReadFile(bin)
			require.NoError(t, err)
			t.Logf("owned authored peer sha256=%x", sha256.Sum256(binary))
			evidence := filepath.Join(t.TempDir(), "native.jsonl")
			// Registered before Service cleanup so failure paths also read release back.
			t.Cleanup(func() {
				snapshot, readErr := exec.CommandContext(fixture.Context(t), "ps", "-axo", "pid=,args=").Output()
				require.NoError(t, readErr)
				require.NotContains(t, string(snapshot), bin, "owned peer must be released even after a failed assertion")
			})
			svc, _ := setup(t, nil)
			_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: kind, Config: runtime.Config{"launch": map[string]any{"executable": bin, "env": testpeer.RuntimeEnv(map[string]string{"PEER_KIND": kind, "PEER_EVIDENCE": evidence})}}}})
			require.NoError(t, err)
			_, err = svc.StartRuntime(fixture.Context(t), "agent")
			require.NoError(t, err)
			cwd, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			opened, err := svc.CreateSession(fixture.Context(t), resource.Session{Metadata: resource.Metadata{Namespace: "one", Name: "continuous"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: cwd}}})
			require.NoError(t, err)
			ref := resource.SessionRef{NativeID: opened.Status.NativeID}
			h, err := transport.New(svc, withTestWriteTimeout(transport.Options{Token: "synthetic"}))
			require.NoError(t, err)
			defer h.Shutdown()
			server := httptest.NewServer(h)
			defer server.Close()
			c := fixture.NewRPCClient(t, server.URL, "synthetic")
			watch, err := c.Subscribe(fixture.Context(t), ref)
			require.NoError(t, err)
			defer watch.Close()
			var observed []events.SessionEvent
			var previous string
			for n := 1; n <= 3; n++ {
				cmd := exec.CommandContext(fixture.Context(t), ctl, "--url", fixture.RPCEndpoint(server.URL), "-o", "json", "session", "prompt", ref.NativeID, "--text", fmt.Sprintf("input-%d", n))
				cmd.Env = []string{"MASS_TOKEN=synthetic"}
				out, err := cmd.Output()
				require.NoError(t, err)
				var receipt rpcwire.PromptReceipt
				require.NoError(t, json.Unmarshal(out, &receipt))
				require.Equal(t, rpcwire.EvidenceYes, receipt.Evidence.Sent)
				require.NotEqual(t, previous, receipt.Submission)
				previous = receipt.Submission
				if kind == "claude" {
					require.Equal(t, rpcwire.EvidenceUnknown, receipt.Evidence.Accepted)
				} else {
					require.Equal(t, rpcwire.EvidenceYes, receipt.Evidence.Accepted)
				}
				answered, message := false, false
				for {
					e, err := watch.Next(fixture.Context(t))
					require.NoError(t, err)
					if p, ok := e.Payload().(events.InteractionRequested); ok {
						require.Equal(t, 2, n, "only the middle input needs approval")
						var answer rpcwire.AnswerReceipt
						err = c.AnswerV7(fixture.Context(t), fixture.RefV7(ref), string(p.Interaction), map[string]any{"outcome": "selected", "optionId": "not-offered"}, &answer)
						var rejection *client.ReceiptError
						require.ErrorAs(t, err, &rejection)
						require.Equal(t, agent.ErrorReasonPermissionOptionNotOffered, rejection.Operation.Reason)
						require.Equal(t, &rpcwire.AnswerReceipt{
							Interaction: string(p.Interaction),
							Evidence:    rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceNo, Accepted: rpcwire.EvidenceUnknown},
						}, rejection.Receipt)
						valid := map[string]any{"outcome": "selected", "optionId": "allow-once"}
						require.NoError(t, c.AnswerV7(fixture.Context(t), fixture.RefV7(ref), string(p.Interaction), valid, &answer))
						require.Equal(t, rpcwire.EvidenceYes, answer.Evidence.Sent)
						require.Equal(t, rpcwire.EvidenceUnknown, answer.Evidence.Accepted)
						require.Error(t, c.AnswerV7(fixture.Context(t), fixture.RefV7(ref), string(p.Interaction), valid, nil), "consumed authority cannot be reused")
						answered = true
					}
					if p, ok := e.Payload().(events.AgentMessage); ok {
						require.Equal(t, []events.ContentBlock{events.Text(fmt.Sprintf("complete-%d", n))}, p.Content)
						require.Nil(t, e.Replay)
						observed = append(observed, e.WithoutNative())
						message = true
					}
					if p, ok := e.Payload().(events.StateUpdate); ok && p.State == events.Idle && message {
						require.Equal(t, n == 2, answered, "middle work must wait for current native approval")
						break
					}
				}
			}
			require.NotEmpty(t, observed)
			page := fixture.AwaitHistory(t, observed[len(observed)-1].EventID, func(page *store.HistoryPage) error {
				return fixture.SaveResult(page)(c.HistoryV7(fixture.Context(t), ref, store.HistoryQuery{}))
			})
			require.Equal(t, observed, page.Events, "complete subscribed facts and public durable history must agree")
			require.NoError(t, fixture.DiscardResult(c.CloseSessionV7(fixture.Context(t), ref, nil)))
			require.NoError(t, c.StopRuntime(fixture.Context(t), "agent", nil))
			data, err := os.ReadFile(evidence)
			require.NoError(t, err)
			lines := strings.Split(strings.TrimSpace(string(data)), "\n")
			require.Len(t, lines, 4)
			var pid int
			for i, line := range lines {
				var entry struct {
					PID, Input int
					Approval   string
				}
				require.NoError(t, json.Unmarshal([]byte(line), &entry))
				require.Equal(t, []int{1, 2, 0, 3}[i], entry.Input)
				if i == 2 {
					require.Equal(t, "permission-2", entry.Approval, "only one answer reaches the original native approval")
				} else {
					require.Empty(t, entry.Approval)
				}
				if i == 0 {
					pid = entry.PID
				}
				require.Equal(t, pid, entry.PID, "all three inputs and the approval use one owned native process")
			}
			out, err := exec.CommandContext(fixture.Context(t), "ps", "-p", strconv.Itoa(pid), "-o", "pid=").Output()
			require.Error(t, err)
			require.Empty(t, out, "owned native process has been reaped")
		})
	}
}
