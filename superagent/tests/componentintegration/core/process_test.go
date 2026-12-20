package core_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestObserveCoreResourceCLI(t *testing.T) {
	f := corefixture.New(t)
	p := f.Start()
	message := corefixture.TriggerInput("cli-resource")
	corefixture.SubmitTriggerInput(t, p, f, message)

	run := func(args ...string) []byte {
		t.Helper()
		args = append([]string{"observe", "--endpoint", p.Endpoint}, args...)
		out, err := corefixture.Command(t.Context(), corefixture.BuildCoreWithGates(t), args...).CombinedOutput()
		require.NoError(t, err, "%s", out)
		return out
	}
	var status struct {
		Core     core.CoreStatus          `json:"core"`
		Massd    corehttp.ComponentStatus `json:"massd"`
		Triggers corehttp.TriggerStatuses `json:"triggers"`
	}
	require.NoError(t, json.Unmarshal(run("status"), &status))
	require.Equal(t, "ready", status.Core.Status)
	require.Equal(t, "ready", status.Massd.Status)
	require.Equal(t, "not_managed", status.Triggers.GitHub.Status)
	var messages model.Page
	require.NoError(t, json.Unmarshal(run("trigger-messages", "--thread-id", message.Message.ThreadID, "--limit", "1"), &messages))
	require.Len(t, messages.Items, 1)
	require.Contains(t, string(messages.Items[0]), "cli-resource")
	require.NoError(t, json.Unmarshal(run("trigger-messages", "--thread-id", "dws:unrelated"), &messages))
	require.Empty(t, messages.Items)

	help := string(run("--help"))
	for _, removed := range []string{"pull-requests", "subscriptions", "relations", "routing-events"} {
		require.NotContains(t, help, removed)
	}
}

func errorCode(t *testing.T, status int, b []byte, wantStatus int, code string) {
	t.Helper()
	var result struct {
		Error model.Error `json:"error"`
	}
	if json.Unmarshal(b, &result) != nil || status != wantStatus || result.Error.Code != code {
		t.Fatalf("want %d/%s, got %d %s", wantStatus, code, status, b)
	}
}

func TestPublicIngressDurability(t *testing.T) {
	f := corefixture.New(t)
	p := f.Start()
	r := corefixture.TriggerInput("message-1")
	r.Message.Meta = json.RawMessage(`{"a":1,"b":"reference","quotedMessage":{"text":"quote"}}`)
	accepted := corefixture.SubmitTriggerInput(t, p, f, r)
	if accepted.Status != "accepted" || accepted.Duplicate || accepted.MessageID != "mass-m1" || accepted.EventID == "" {
		t.Fatalf("bad receipt %+v", accepted)
	}
	same := corefixture.SubmitTriggerInput(t, p, f, r)
	if want := accepted; !same.Duplicate || same.MessageID != want.MessageID || same.EventID != want.EventID || same.AcceptedAt != want.AcceptedAt {
		t.Fatalf("operation replay changed receipt: %+v %+v", accepted, same)
	}
	r.OperationID = "replayed-by-other-instance"
	r.Message.Meta = json.RawMessage(`{"collectorDiagnostic":"another-process"}`)
	duplicate := corefixture.SubmitTriggerInput(t, p, f, r)
	if !duplicate.Duplicate || duplicate.MessageID != accepted.MessageID || duplicate.AcceptedAt != accepted.AcceptedAt || duplicate.EventID != accepted.EventID {
		t.Fatalf("bad dedup %+v", duplicate)
	}
	for _, change := range []string{"content", "thread", "reply"} {
		t.Run(change, func(t *testing.T) {
			conflict := corefixture.TriggerInput("message-1")
			conflict.OperationID = "conflict-" + change
			switch change {
			case "content":
				conflict.Message.Content[0].Text.Text = "changed"
			case "thread":
				conflict.Message.ThreadID = corefixture.FixtureThreadID("other")
			case "reply":
				conflict.ReplyTarget = json.RawMessage(`{"anotherAddress":"opaque"}`)
			}
			status, b := corefixture.Request(t, "POST", p.Endpoint, "/apis/core/v1/trigger-messages", f.Token, conflict)
			errorCode(t, status, b, 409, "conflict")
		})
	}
	if len(corefixture.Page(t, p, "trigger-messages").Items) != 1 || len(corefixture.Page(t, p, "threads").Items) != 1 || len(corefixture.Page(t, p, "internal-events").Items) != 1 {
		t.Fatal("duplicate/failed commands created records")
	}
	event := corefixture.Page(t, p, "internal-events")
	if !bytes.Contains(event.Items[0], []byte(`"status":"pending"`)) || !bytes.Contains(event.Items[0], []byte(`"kind":"route_request"`)) {
		t.Fatal("event was not pending")
	}
	status, b := corefixture.Request(t, "GET", p.Endpoint, "/apis/core/v1/trigger-messages/"+accepted.MessageID, "", nil)
	if status != 200 {
		t.Fatalf("detail %s", b)
	}
	var m core.Message
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	require.Equal(t, accepted.AcceptedAt, m.ReceivedAt)
	require.Equal(t, accepted.MessageID, m.ID)
	require.Equal(t, r.Message.SourceMessageID, m.SourceMessageID)
	require.Equal(t, r.Message.Content, m.Content)
	require.JSONEq(t, `{"a":1,"b":"reference","quotedMessage":{"text":"quote"}}`, string(m.TriggerMeta))
	require.Equal(t, r.Message.ThreadID, accepted.ThreadID)
	// Queries through the shipped CLI require no source credential.
	cmd := exec.CommandContext(context.Background(), corefixture.BuildCoreWithGates(t), "observe", "trigger-messages", accepted.MessageID, "--endpoint", p.Endpoint)
	cmd.Env = []string{"HOME=" + f.Dir, "PATH=" + f.Dir, corefixture.RaceEnv()}
	out, err := cmd.CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte(accepted.MessageID)) {
		t.Fatalf("CLI: %v %s", err, out)
	}
	p.Stop(t, true)
	p = f.Start()
	if got := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("message-2")); got.MessageID != "mass-m2" {
		t.Fatalf("numbering did not resume after restart: %+v", got)
	}
	if len(corefixture.Page(t, p, "trigger-messages").Items) != 2 || len(corefixture.Page(t, p, "internal-events").Items) != 2 {
		t.Fatal("restart lost commit")
	}
	replay := corefixture.SubmitTriggerInput(t, p, f, r)
	if replay != duplicate {
		t.Fatal("persisted operation receipt changed after restart")
	}
	t.Logf("durable receipt message=%s event=%s thread=%s", accepted.MessageID, accepted.EventID, accepted.ThreadID)
}

func TestPublicAdmissionKeepsTriggerMetadataOpaque(t *testing.T) {
	f := corefixture.New(t)
	p := f.Start()
	r := corefixture.TriggerInput("group-message-1")
	r.ReplyTarget = nil
	r.Message.Meta = json.RawMessage(`{"addressed":"broadcast","sender":"source-specific"}`)
	r.Message.Content[0].Text.Text = "Original group message\n\nGroup instructions"
	accepted := corefixture.SubmitTriggerInput(t, p, f, r)
	message := corefixture.ReadRecord[core.Message](t, p, "trigger-messages/"+accepted.MessageID)
	require.Equal(t, r.Message.SourceMessageID, message.SourceMessageID)
	require.Equal(t, r.Message.Content, message.Content)
	require.JSONEq(t, string(r.Message.Meta), string(message.TriggerMeta))
	require.Empty(t, message.ReplyTarget)
}

func TestPublicAuthenticationAndReadOnly(t *testing.T) {
	f := corefixture.New(t)
	p := f.Start()
	r := corefixture.TriggerInput("one")
	for _, path := range []string{
		"/v1/channel/messages", "/v1/channel/outbox/result", "/v1/observer/health", "/v1/operator/input-recovery",
		"/v1/core/issues", "/v1/core/trigger-messages", "/v1/core/outbox-messages", "/v1/core/scheduled-tasks",
		"/v1/telemetry/performance", "/v1/telemetry/traces", "/v1/telemetry/metrics",
		"/massd/livez", "/massd/readyz", "/massd/jsonrpc", "/superagent/", "/apis/unknown",
		"/apis/core/v1/pull-requests", "/apis/core/v1/subscriptions", "/apis/core/v1/relations", "/apis/core/v1/routing-events", "/apis/core/v1/trigger-message-receipts",
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			status, body := corefixture.Request(t, method, p.Endpoint, path, f.Token, nil)
			errorCode(t, status, body, http.StatusNotFound, "not_found")
		}
	}
	status, b := corefixture.Request(t, "POST", p.Endpoint, "/apis/core/v1/trigger-messages", "", r)
	errorCode(t, status, b, 401, "unauthorized")
	for _, field := range []string{"source", "accountId", "threadRef", "text", "actor", "addressed", "channel", "quotedMessage"} {
		t.Run(field, func(t *testing.T) {
			bad := map[string]any{"operationId": "legacy-" + field, "message": map[string]any{
				"sourceMessageId": field, "threadId": r.Message.ThreadID, "content": r.Message.Content, field: "legacy",
			}}
			gotStatus, gotBody := corefixture.Request(t, "POST", p.Endpoint, "/apis/core/v1/trigger-messages", f.Token, bad)
			errorCode(t, gotStatus, gotBody, 400, "invalid_argument")
		})
	}
	reservedThread := r
	reservedThread.Message.ThreadID = "core%3Ascheduled-task:mass-st1"
	status, b = corefixture.Request(t, "POST", p.Endpoint, "/apis/core/v1/trigger-messages", f.Token, reservedThread)
	errorCode(t, status, b, 403, "forbidden")
	for _, path := range []string{"/apis/core/v1/threads", "/apis/core/v1/internal-events", "/status"} {
		for _, method := range []string{"POST", "PUT", "PATCH", "DELETE"} {
			gotStatus, _ := corefixture.Request(t, method, p.Endpoint, path, f.Token, map[string]string{"write": "no"})
			if gotStatus != 405 {
				t.Fatalf("write allowed: %s %s %d", method, path, gotStatus)
			}
		}
	}
	for _, h := range []string{"Origin", "Sec-Fetch-Site", "Host"} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, p.Endpoint+"/apis/core/v1/trigger-messages", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		switch h {
		case "Host":
			req.Host = "evil.example"
		case "Origin":
			req.Header.Set(h, "https://evil.example")
		default:
			req.Header.Set(h, "cross-site")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatal("foreign browser request accepted")
		}
	}
	if len(corefixture.Page(t, p, "trigger-messages").Items) != 0 {
		t.Fatal("rejected requests wrote state")
	}
	r.Message.Content[0].Text.Text = "Untrusted content: " + f.Token + " <script>window.attack=true</script>"
	corefixture.SubmitTriggerInput(t, p, f, r)
	_, b = corefixture.Request(t, "GET", p.Endpoint, "/apis/core/v1/trigger-messages", "", nil)
	if bytes.Contains(b, []byte(f.Token)) || !bytes.Contains(b, []byte("[redacted]")) {
		t.Fatal("query leaked source credential")
	}
	status, b = corefixture.Request(t, "HEAD", p.Endpoint, "/apis/core/v1/trigger-messages", "", nil)
	if status != 200 || len(b) != 0 {
		t.Fatal("HEAD returned body")
	}
}

func TestPublicStablePagination(t *testing.T) {
	f := corefixture.New(t)
	p := f.Start()
	for i := range 6 {
		corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput(strconv.Itoa(i)))
	}
	status, b := corefixture.Request(t, "GET", p.Endpoint, "/apis/core/v1/trigger-messages?limit=2", "", nil)
	if status != 200 {
		t.Fatalf("list %s", b)
	}
	var first model.Page
	if err := json.Unmarshal(b, &first); err != nil {
		t.Fatal(err)
	}
	if len(first.Items) != 2 || first.NextCursor == "" {
		t.Fatal("missing cursor")
	}
	corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("after-snapshot"))
	seen := map[string]bool{}
	result := first
	for {
		for _, b := range result.Items {
			var m core.Message
			if err := json.Unmarshal(b, &m); err != nil {
				t.Fatal(err)
			}
			if seen[m.ID] {
				t.Fatal("duplicate pagination row")
			}
			seen[m.ID] = true
			if m.SourceMessageID == "after-snapshot" {
				t.Fatal("cursor drifted into new snapshot")
			}
		}
		if result.NextCursor == "" {
			break
		}
		status, b = corefixture.Request(t, "GET", p.Endpoint, "/apis/core/v1/trigger-messages?limit=2&cursor="+result.NextCursor, "", nil)
		if status != 200 {
			t.Fatalf("cursor %s", b)
		}
		result = model.Page{}
		if err := json.Unmarshal(b, &result); err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) != 6 {
		t.Fatalf("pagination lost rows %d", len(seen))
	}
	for _, path := range []string{"trigger-messages?limit=201", "trigger-messages?limit=0", "trigger-messages?cursor=bad", "threads?cursor=" + first.NextCursor, "trigger-messages?cursor=" + first.NextCursor + "&threadId=other"} {
		status, b = corefixture.Request(t, "GET", p.Endpoint, "/apis/core/v1/"+path, "", nil)
		errorCode(t, status, b, 400, "invalid_argument")
	}
}

func TestPublicCrashCommitBoundary(t *testing.T) {
	for _, stage := range []string{"before_commit", "after_commit"} {
		t.Run(stage, func(t *testing.T) {
			f := corefixture.New(t)
			gate := t.TempDir()
			receiver, _ := corefixture.OTLPReceiver(t, "")
			env := append(corefixture.TraceTestEnv(receiver.URL),
				"SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
			p := f.Start(env...)
			r := corefixture.TriggerInput("crash")
			outcome := make(chan error, 1)
			go func() {
				b, _ := json.Marshal(r)
				req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, p.Endpoint+"/apis/core/v1/trigger-messages", bytes.NewReader(b))
				if err != nil {
					outcome <- err
					return
				}
				req.Header.Set("Authorization", "Bearer "+f.Token)
				corefixture.SetTriggerHeaders(req, corefixture.TriggerSource)
				req.Header.Set("Content-Type", "application/json")
				c := http.Client{Timeout: 15 * time.Second}
				resp, err := c.Do(req)
				if resp != nil {
					_ = resp.Body.Close()
					if resp.StatusCode == http.StatusOK {
						err = errors.New("unexpected receipt before gate release")
					}
				}
				outcome <- err
			}()
			deadline := time.Now().Add(10 * time.Second)
			for {
				if _, err := os.Stat(filepath.Join(gate, stage)); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("commit gate not reached")
				}
				time.Sleep(10 * time.Millisecond)
			}
			p.Stop(t, true)
			if err := <-outcome; err == nil {
				t.Fatal("killed request unexpectedly succeeded")
			}
			p = f.Start()
			count := 0
			if stage == "after_commit" {
				count = 1
			}
			for _, kind := range []string{"trigger-messages", "threads", "internal-events"} {
				if len(corefixture.Page(t, p, kind).Items) != count {
					t.Fatalf("partial transaction after %s in %s", stage, kind)
				}
			}
			db, err := sql.Open("sqlite", "file:"+filepath.Join(f.Data, "core.sqlite")+"?mode=ro")
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			var associations int
			require.NoError(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM trace_associations").Scan(&associations))
			require.Equal(t, 2*count, associations, "Message and delivery associations commit with their objects")
			receipt := corefixture.SubmitTriggerInput(t, p, f, r)
			if receipt.Status != "accepted" {
				t.Fatal("recovery replay failed")
			}
			for _, kind := range []string{"trigger-messages", "threads", "internal-events"} {
				if len(corefixture.Page(t, p, kind).Items) != 1 {
					t.Fatal("recovery replay duplicated records")
				}
			}
			t.Logf("%s: after kill all three collections=%d, same-operation recovery leaves one logical message/event", stage, count)
		})
	}
}

func TestPublicOwnershipLegacyAndStorage(t *testing.T) {
	t.Run("exclusive_and_restart", func(t *testing.T) {
		f := corefixture.New(t)
		p := f.Start()
		f.Fails("conflict")
		accepted := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("retained"))
		p.Stop(t, false)
		p = f.Start()
		require.Len(t, corefixture.Page(t, p, "trigger-messages").Items, 1)
		replay := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("retained"))
		require.True(t, replay.Duplicate)
		require.Equal(t, accepted.MessageID, replay.MessageID)
	})
	t.Run("legacy_untouched", func(t *testing.T) {
		f := corefixture.New(t)
		if err := os.MkdirAll(f.Data, 0o700); err != nil {
			t.Fatal(err)
		}
		legacy := `{"version":4,"tickets":[{"id":"old"}]}`
		path := filepath.Join(f.Data, "state.json")
		corefixture.WriteFile(t, path, legacy)
		f.Fails("failed_precondition")
		b, err := os.ReadFile(path)
		if err != nil || string(b) != legacy {
			t.Fatal("old data changed")
		}
		entries, err := os.ReadDir(f.Data)
		if err != nil || len(entries) != 1 {
			t.Fatal("old directory mutated")
		}
	})
	t.Run("storage_quota", func(t *testing.T) {
		f := corefixture.New(t)
		// Leave room for the nine-table schema. The 512 KiB body
		// alone still exceeds the entire 448 KiB database budget.
		f.Configure(112)
		p := f.Start()
		r := corefixture.TriggerInput("oversize")
		r.Message.Content[0].Text.Text = strings.Repeat("x", 512*1024)
		status, b := corefixture.Request(t, "POST", p.Endpoint, "/apis/core/v1/trigger-messages", f.Token, r)
		errorCode(t, status, b, 503, "unavailable")
		for _, kind := range []string{"trigger-messages", "threads", "internal-events"} {
			if len(corefixture.Page(t, p, kind).Items) != 0 {
				t.Fatal("failed persistence left partial state")
			}
		}
		p.Stop(t, true)
		f.Configure(0)
		p = f.Start()
		if len(corefixture.Page(t, p, "trigger-messages").Items) != 0 {
			t.Fatal("storage failure was committed")
		}
		corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("oversize"))
	})
	t.Run("invalid_database", func(t *testing.T) {
		f := corefixture.New(t)
		if err := os.MkdirAll(f.Data, 0o700); err != nil {
			t.Fatal(err)
		}
		corefixture.WriteFile(t, filepath.Join(f.Data, "core.sqlite"), "not sqlite")
		f.Fails("failed_precondition")
	})
}

func TestPublicConcurrentDuplicate(t *testing.T) {
	f := corefixture.New(t)
	p := f.Start()
	var wg sync.WaitGroup
	ids := make(chan string, 12)
	for i := range 12 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := corefixture.TriggerInput("concurrent")
			r.OperationID = "instance-" + strconv.Itoa(i)
			ids <- corefixture.SubmitTriggerInput(t, p, f, r).MessageID
		}(i)
	}
	wg.Wait()
	close(ids)
	id := ""
	for value := range ids {
		if id != "" && value != id {
			t.Fatal("concurrent duplicates differ")
		}
		id = value
	}
	if len(corefixture.Page(t, p, "internal-events").Items) != 1 {
		t.Fatal("concurrent duplicate event")
	}
}

func TestPublicOptionalReplyAddress(t *testing.T) {
	f := corefixture.New(t)
	p := f.Start()
	r := corefixture.TriggerInput("no-reply-address")
	r.ReplyTarget = nil
	receipt := corefixture.SubmitTriggerInput(t, p, f, r)
	status, b := corefixture.Request(t, "GET", p.Endpoint, "/apis/core/v1/trigger-messages/"+receipt.MessageID, "", nil)
	var m core.Message
	if status != 200 || json.Unmarshal(b, &m) != nil || len(m.ReplyTarget) != 0 {
		t.Fatalf("reply address was required or fabricated: %s", b)
	}
	duplicate := r
	duplicate.OperationID = "another-operation"
	if got := corefixture.SubmitTriggerInput(t, p, f, duplicate); got.MessageID != receipt.MessageID || !got.Duplicate {
		t.Fatal("addressless replay changed identity")
	}
	r.OperationID = "conflicting-address"
	r.ReplyTarget = json.RawMessage(`{"resource":"https://example.com/review/3","replyTokenRef":"external-adapter-reference"}`)
	status, b = corefixture.Request(t, "POST", p.Endpoint, "/apis/core/v1/trigger-messages", f.Token, r)
	errorCode(t, status, b, 409, "conflict")
	r = corefixture.TriggerInput("generic-reply-address")
	r.ReplyTarget = json.RawMessage(`{"resource":"https://example.com/review/3"}`)
	corefixture.SubmitTriggerInput(t, p, f, r)
}

func TestConfigDefaultAndExplicitListen(t *testing.T) {
	f := corefixture.New(t)
	b, err := os.ReadFile(f.Config)
	if err != nil {
		t.Fatal(err)
	}
	corefixture.WriteFile(t, f.Config, strings.Replace(string(b), "listen: 127.0.0.1:0\n", "", 1))
	c, err := core.LoadConfig(f.Config)
	if err != nil || c.Listen != "127.0.0.1:24370" {
		t.Fatalf("default listen %s %v", c.Listen, err)
	}
	corefixture.WriteFile(t, f.Config, strings.Replace(string(b), "listen: 127.0.0.1:0", "listen: 0.0.0.0:0", 1))
	c, err = core.LoadConfig(f.Config)
	if err != nil || c.Listen != "0.0.0.0:0" {
		t.Fatalf("explicit bind refused %s %v", c.Listen, err)
	}
	// Exercise explicit wildcard binding through an actual loopback connection.
	p := f.Start()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(p.Endpoint, "http://"))
	p.Endpoint = "http://127.0.0.1:" + port
	status, b := corefixture.Request(t, "POST", p.Endpoint, "/apis/core/v1/trigger-messages", "", corefixture.TriggerInput("unauth"))
	errorCode(t, status, b, 401, "unauthorized")
	corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("explicit-bind"))
}

func TestUnknownSchemaCompatibilityFixture(t *testing.T) {
	for _, version := range []int{19, 20, 999} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			assertUnsupportedSchemaPreserved(t, version)
		})
	}
}

func assertUnsupportedSchemaPreserved(t *testing.T, version int) {
	t.Helper()
	f := corefixture.New(t)
	if err := os.MkdirAll(f.Data, 0o700); err != nil {
		t.Fatal(err)
	}
	// Only schema metadata is synthesized, never business rows or ingress inputs.
	path := filepath.Join(f.Data, "core.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(context.Background(), fmt.Sprintf("PRAGMA application_id=1398096210; PRAGMA user_version=%d;", version)); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f.Fails("unsupported")
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("unsupported schema file changed")
	}
}

func TestPublicSpecialDataPathAndCLIError(t *testing.T) {
	f := corefixture.New(t)
	f.Data = filepath.Join(f.Dir, "data?#%原文")
	f.Configure(0)
	p := f.Start()
	corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("special-path"))
	cmd := exec.CommandContext(context.Background(), corefixture.BuildCoreWithGates(t), "observe", "trigger-messages", "--endpoint", p.Endpoint, "--limit", "201")
	cmd.Env = []string{"HOME=" + f.Dir, "PATH=" + f.Dir, corefixture.RaceEnv()}
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatal("invalid read CLI succeeded")
	}
	var result struct {
		Error model.Error `json:"error"`
	}
	if json.Unmarshal(out, &result) != nil || result.Error.Code != "invalid_argument" {
		t.Fatalf("CLI lost structured error: %s", out)
	}
	p.Stop(t, true)
	p = f.Start()
	if len(corefixture.Page(t, p, "trigger-messages").Items) != 1 {
		t.Fatal("special-path database was not reopened")
	}
}
