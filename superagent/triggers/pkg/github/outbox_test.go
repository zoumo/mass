package github

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
	"github.com/zoumo/mass/superagent/triggers/internal/triggerdb"
)

func TestGitHubOutboxReceiptIdentity(t *testing.T) {
	const sent = `{"id":"item","status":"sent"}`
	const delivered = `{"id":"item","source":"github","accountId":"1","status":"sent"}`
	const failed = `{"id":"item","status":"failed","receipt":{"errorCode":"denied"}}`
	config := githubConfig{AccountID: "1", DatabasePath: filepath.Join(t.TempDir(), "github.sqlite")}
	store, closeDB, err := openGitHubStore(t.Context(), config)
	require.NoError(t, err)
	defer closeDB()
	target := githubReplyTarget{Repository: "demo/project", SubjectType: "issue", Number: 42, SubjectID: "123"}
	for _, tc := range []struct {
		name, body          string
		readStatus          int
		rejected, confirmed bool
	}{
		{"compact sent", sent, 0, false, true},
		{"failure receipt", failed, 0, true, true},
		{"missing receipt", `{"id":"item","status":"failed"}`, 0, true, false},
		{"bad patch", "{", 0, false, false},
		{"wrong patch id", strings.Replace(sent, "item", "other", 1), 0, false, false},
		{"conflict", delivered, 200, false, true},
		{"conflict failure", strings.Replace(delivered, `"status":"sent"`, `"status":"failed","receipt":{"errorCode":"denied"}`, 1), 200, true, true},
		{"wrong account", strings.Replace(delivered, "1", "2", 1), 200, false, false},
		{"missing account", strings.Replace(delivered, `"accountId":"1",`, "", 1), 200, false, false},
		{"wrong source", strings.Replace(delivered, "github", "other", 1), 200, false, false},
		{"missing source", strings.Replace(delivered, `"source":"github",`, "", 1), 200, false, false},
		{"wrong id", strings.Replace(delivered, "item", "other", 1), 200, false, false},
		{"wrong result", strings.Replace(delivered, "sent", "pending", 1), 200, false, false},
		{"not found", `{"error":{"code":"not_found","retryable":false}}`, 404, false, false},
		{"read failure", "", 502, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evidence := githubOutboxEvidence{Target: target, Phase: githubOutboxSent, CommentID: 12, URL: "https://example.org/12"}
			if tc.rejected {
				evidence = githubOutboxEvidence{Target: target, Phase: githubOutboxRejected, ErrorCode: "denied"}
			}
			require.NoError(t, store.saveOutboxEvidence("item", evidence))
			before, err := store.outboxEvidence("item")
			require.NoError(t, err)
			var patches, reads, posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					posts.Add(1)
					return
				}
				if r.URL.Path != coreclient.OutboxMessagesPath+"/item" || r.Header.Get("X-Superagent-Account-Id") != "1" || r.Header.Get("X-Superagent-Source") != githubSource {
					t.Error("unexpected Core request")
				}
				switch r.Method {
				case http.MethodPatch:
					patches.Add(1)
					if tc.readStatus != 0 {
						w.WriteHeader(http.StatusConflict)
						_, _ = io.WriteString(w, `{"error":{"code":"conflict","retryable":false}}`)
						return
					}
				case http.MethodGet:
					reads.Add(1)
					if tc.readStatus == 0 || r.URL.Query().Get("view") != "delivery" {
						t.Error("unexpected read")
						return
					}
					w.WriteHeader(tc.readStatus)
				default:
					t.Error("unexpected method")
				}
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			client, err := coreclient.New(server.URL, time.Second, strings.Repeat("x", 32), githubSource, "1")
			require.NoError(t, err)
			var logs strings.Builder
			adapter := githubTrigger{config: config, store: store, core: client, api: newGitHubAPI(server.URL, "fixture", time.Second), log: json.NewEncoder(&logs)}
			item := githubOutboxItem{ID: "item", Source: githubSource, AccountID: "2", Status: "pending"}
			require.NoError(t, adapter.deliverOutbox(t.Context(), item))
			require.Zero(t, patches.Load())
			require.Zero(t, posts.Load())
			require.Empty(t, logs.String())
			item.AccountID = "1"
			require.NoError(t, adapter.deliverOutbox(t.Context(), item))
			require.EqualValues(t, 1, patches.Load())
			require.Zero(t, posts.Load())
			if tc.readStatus != 0 {
				require.EqualValues(t, 1, reads.Load())
			} else {
				require.Zero(t, reads.Load())
			}
			event := "github_outbox_receipt_unconfirmed"
			if tc.confirmed {
				event = "github_outbox_sent"
				if tc.rejected {
					event = "github_outbox_permanent_failure"
				}
			}
			require.Contains(t, logs.String(), event)
			after, err := store.outboxEvidence("item")
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestGitHubOutboxChecksDestinationBeforePosting(t *testing.T) {
	for _, tc := range []struct {
		name, target, content, outcome, code string
		allow                                string
		parent, post                         int
		phase                                githubOutboxPhase
		cancel, limitOnFinalParent           bool
	}{
		{name: "no repository grants", outcome: "permanent_failure", code: "github_reply_disabled"},
		{name: "not in repository grants", allow: "demo/other", outcome: "permanent_failure", code: "github_reply_disabled"},
		{name: "unsupported target", allow: "demo/project", target: `"version":2,"kind":"discussion_comment","repository":"demo/project","subjectType":"issue","number":42,"subjectId":"123"`, outcome: "permanent_failure", code: "github_invalid_reply_target"},
		{name: "uncanonical subject id", allow: "demo/project", target: `"version":1,"kind":"discussion_comment","repository":"demo/project","subjectType":"issue","number":42,"subjectId":"0123"`, outcome: "permanent_failure", code: "github_invalid_reply_target"},
		{name: "unsafe repository", allow: "demo/project", target: `"version":1,"kind":"discussion_comment","repository":"demo/..","subjectType":"issue","number":42,"subjectId":"123"`, outcome: "permanent_failure", code: "github_invalid_reply_target"},
		{name: "non Markdown", allow: "demo/project", content: `{"type":"options","data":{"prompt":"Choose"}}`, outcome: "permanent_failure", code: "github_reply_requires_markdown"},
		{name: "reserved marker", allow: "demo/project", content: `{"type":"markdown","data":{"text":"<!-- mass-superagent:outbox:v1:fake -->"}}`, outcome: "permanent_failure", code: "github_reply_reserved_marker"},
		{name: "missing parent", allow: "demo/project", parent: http.StatusNotFound, outcome: "permanent_failure", code: "github_http_404"},
		{name: "parent redirect", allow: "demo/project", parent: http.StatusMovedPermanently, outcome: "permanent_failure", code: "github_http_301"},
		{name: "parent replaced", allow: "demo/project", parent: http.StatusOK, outcome: "permanent_failure", code: "github_reply_target_changed"},
		{name: "parent timeout", allow: "demo/project", parent: http.StatusGatewayTimeout, outcome: "retryable_failure", code: "github_http_504"},
		{name: "final parent exhausts quota", allow: "demo/project", limitOnFinalParent: true, outcome: "retryable_failure", code: "github_rate_limited"},
		{name: "POST redirect", allow: "demo/project", post: http.StatusTemporaryRedirect, outcome: "permanent_failure", code: "github_http_307", phase: githubOutboxRejected},
		{name: "POST forbidden", allow: "demo/project", post: http.StatusForbidden, outcome: "permanent_failure", code: "github_http_403", phase: githubOutboxRejected},
		{name: "POST 5xx", allow: "demo/project", post: http.StatusBadGateway, outcome: "unknown", code: githubOutboxUnknownCode, phase: githubOutboxUnknown},
		{name: "POST invalid result", allow: "demo/project", post: http.StatusCreated, outcome: "unknown", code: githubOutboxUnknownCode, phase: githubOutboxUnknown},
		{name: "shutdown during POST", allow: "demo/project", post: http.StatusCreated, cancel: true, outcome: "unknown", code: githubOutboxUnknownCode, phase: githubOutboxUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var parentCalls, calls atomic.Int32
			reset := time.Now().Add(5 * time.Minute).Unix()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/demo/project/issues/42":
					w.Header().Set("Location", "/redirected")
					if tc.limitOnFinalParent && parentCalls.Add(1) == 2 {
						w.Header().Set("X-RateLimit-Remaining", "0")
						w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset, 10))
					}
					if tc.parent != 0 {
						w.WriteHeader(tc.parent)
						_, _ = io.WriteString(w, `{"id":456,"number":42}`)
						return
					}
					_, _ = io.WriteString(w, `{"id":123,"number":42}`)
				case "/repos/demo/project/issues/42/comments":
					if r.Method == http.MethodGet {
						_, _ = io.WriteString(w, `[]`)
						return
					}
					calls.Add(1)
					if tc.post == 0 {
						t.Error("unexpected GitHub POST")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if tc.cancel {
						_, _ = io.Copy(io.Discard, r.Body)
						cancel()
						select {
						case <-r.Context().Done():
						case <-time.After(time.Second):
							t.Error("GitHub POST context did not cancel")
						}
						return
					}
					w.Header().Set("Location", "/redirected")
					w.WriteHeader(tc.post)
					_, _ = io.WriteString(w, `{"not":[}`)
				default:
					t.Errorf("unexpected GitHub request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer upstream.Close()
			writes := make(chan githubOutboxResult, 1)
			core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var result githubOutboxResult
				if r.Method != http.MethodPatch || r.URL.Path != coreclient.OutboxMessagesPath+"/item" ||
					r.Header.Get("X-Superagent-Source") != "github" || r.Header.Get("X-Superagent-Account-Id") != "1" ||
					json.NewDecoder(r.Body).Decode(&result) != nil {
					t.Error("unexpected Core Outbox receipt request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				writes <- result
				_, _ = io.WriteString(w, `{"id":"item","status":"failed"}`)
			}))
			defer core.Close()
			client, err := coreclient.New(core.URL, time.Second, strings.Repeat("x", 32), githubSource, "1")
			require.NoError(t, err)
			config := githubConfig{AccountID: "1", DatabasePath: filepath.Join(t.TempDir(), "github.sqlite")}
			if tc.allow != "" {
				config.Repositories = []githubRepository{{Repository: tc.allow, ReplyEnabled: new(true)}}
			}
			store, closeDB, err := openGitHubStore(t.Context(), config)
			require.NoError(t, err)
			defer closeDB()
			adapter := githubTrigger{
				config: config, api: newGitHubAPI(upstream.URL, "fixture", time.Second), store: store,
				core: client, log: json.NewEncoder(io.Discard),
			}
			target := tc.target
			if target == "" {
				target = `"version":1,"kind":"discussion_comment","repository":"demo/project","subjectType":"issue","number":42,"subjectId":"123"`
			}
			content := tc.content
			if content == "" {
				content = `{"type":"markdown","data":{"text":"Hello"}}`
			}
			var item githubOutboxItem
			input := `{"id":"item","source":"github","accountId":"1","status":"pending","replyTarget":{` + target + `},"content":` + content + `}`
			require.NoError(t, json.Unmarshal([]byte(input), &item))
			require.NoError(t, adapter.deliverOutbox(ctx, item))
			require.Len(t, writes, 1)
			command := <-writes
			evidence, err := store.outboxEvidence(item.ID)
			require.NoError(t, err)
			if tc.limitOnFinalParent {
				require.EqualValues(t, 2, parentCalls.Load())
				pause, err := store.rateLimit()
				require.NoError(t, err)
				require.True(t, pause.Equal(time.Unix(reset, 0)))
				require.Empty(t, evidence)
			}
			require.Equal(t, githubOutboxResult{Expected: githubOutboxState{Status: "pending"}, Outcome: tc.outcome, ErrorCode: tc.code}, command)
			require.Equal(t, tc.phase, evidence.Phase)
			if tc.post == 0 {
				require.Zero(t, calls.Load())
			} else {
				require.EqualValues(t, 1, calls.Load())
			}
		})
	}
}

type githubOutboxTestTransport func(*http.Request) (*http.Response, error)

func (transport githubOutboxTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestGitHubOutboxManagedEgressOutcomes(t *testing.T) {
	const commentPath = "/repos/demo/project/issues/42/comments"
	credential := corehttp.GitHubEgressRequest{
		Token: "fixture", File: corehttp.CredentialFileID{Inode: 1}, PathHash: sha256.Sum256([]byte("/fixture/github.token")),
	}
	var mode, posts, lookups atomic.Int32
	receipts := make(chan githubOutboxResult, 8)
	loopback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id, found := strings.CutPrefix(r.URL.Path, coreclient.OutboxMessagesPath+"/"); found && r.Method == http.MethodPatch {
			var receipt githubOutboxResult
			if json.NewDecoder(r.Body).Decode(&receipt) != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			receipts <- receipt
			state := githubOutboxState{
				Status:  "failed",
				Receipt: &githubOutboxReceipt{ErrorCode: receipt.ErrorCode, Uncertain: receipt.Outcome == "unknown"},
			}
			response := githubOutboxItem{ID: id, githubOutboxState: state}
			if receipt.Outcome == "sent" {
				response.Status = "sent"
			} else if receipt.Outcome != "permanent_failure" {
				response.Receipt.RetryAt = time.Now().Add(time.Second).Format(time.RFC3339Nano)
			}
			_ = json.NewEncoder(w).Encode(response)
			return
		}
		var frame corehttp.GitHubEgressRequest
		if r.URL.Path != corehttp.GitHubEgressPath || r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&frame) != nil {
			t.Error("invalid private egress request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if frame.Token != credential.Token || frame.File != credential.File || frame.PathHash != credential.PathHash {
			t.Error("unexpected GitHub credential binding")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch {
		case frame.Method == http.MethodGet && strings.HasPrefix(frame.URI, commentPath+"?"):
			lookups.Add(1)
			w.Header().Set(corehttp.GitHubEgressStatus, "200")
			_, _ = io.WriteString(w, `[]`)
		case frame.Method == http.MethodGet && frame.URI == "/repos/demo/project/issues/42":
			w.Header().Set(corehttp.GitHubEgressStatus, "200")
			_, _ = io.WriteString(w, `{"id":123,"number":42}`)
		case frame.Method == http.MethodPost && frame.URI == commentPath:
			switch mode.Load() {
			case 0:
				w.WriteHeader(http.StatusServiceUnavailable)
			case 1:
				posts.Add(1)
				var comment githubOutboxComment
				if json.Unmarshal(frame.Body, &comment) != nil {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				comment.ID = 7
				comment.URL = "https://github.com/demo/project/issues/42#issuecomment-7"
				comment.User.ID = 1
				w.Header().Set(corehttp.GitHubEgressStatus, "201")
				_ = json.NewEncoder(w).Encode(comment)
			case 2:
				posts.Add(1)
				w.WriteHeader(http.StatusBadGateway)
			case 3:
				w.WriteHeader(http.StatusConflict)
			case 4:
				posts.Add(1)
				w.Header().Set(corehttp.GitHubEgressStatus, "503")
				w.WriteHeader(http.StatusOK)
			case 5:
				w.WriteHeader(http.StatusForbidden)
			}
		default:
			t.Error("unexpected upstream operation")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(loopback.Close)
	coreToken := strings.Repeat("x", 32)
	client, err := coreclient.New(loopback.URL, time.Second, coreToken, githubSource, "1")
	require.NoError(t, err)
	config := githubConfig{
		AccountID: "1", DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: []githubRepository{{Repository: "demo/project", ReplyEnabled: new(true)}},
	}
	store, closeDB, err := openGitHubStore(t.Context(), config)
	require.NoError(t, err)
	defer closeDB()
	api := newGitHubAPI(loopback.URL, "fixture", time.Second)
	api.managedTransport = newGitHubEgress(loopback.URL, coreToken, credential)
	adapter := githubTrigger{config: config, api: api, store: store, core: client, log: json.NewEncoder(io.Discard)}
	var item githubOutboxItem
	require.NoError(t, json.Unmarshal([]byte(`{"id":"item","source":"github","accountId":"1","status":"pending",
		"replyTarget":{"version":1,"kind":"discussion_comment","repository":"demo/project","subjectType":"issue","number":42,"subjectId":"123"},
		"content":{"type":"markdown","data":{"text":"Hello"}}}`), &item))
	deliver := func(outcome, code string, phase githubOutboxPhase, postCount int32) {
		t.Helper()
		require.NoError(t, adapter.deliverOutbox(t.Context(), item))
		require.Len(t, receipts, 1)
		receipt := <-receipts
		require.Equal(t, outcome, receipt.Outcome)
		require.Equal(t, code, receipt.ErrorCode)
		evidence, err := store.outboxEvidence(item.ID)
		require.NoError(t, err)
		require.Equal(t, phase, evidence.Phase)
		require.Equal(t, postCount, posts.Load())
	}
	deliver("retryable_failure", errGitHubEgressUnavailable.Error(), githubOutboxRetryable, 0)
	mode.Store(1)
	deliver("retryable_failure", errGitHubEgressUnavailable.Error(), githubOutboxRetryable, 0)
	item.githubOutboxState = githubOutboxState{Status: "failed", Receipt: &githubOutboxReceipt{
		ErrorCode: errGitHubEgressUnavailable.Error(), RetryAt: time.Now().Add(-time.Second).Format(time.RFC3339Nano),
	}}
	deliver("sent", "", githubOutboxSent, 1)
	item.ID = "unknown"
	item.githubOutboxState = githubOutboxState{Status: "pending"}
	mode.Store(2)
	deliver("unknown", githubOutboxUnknownCode, githubOutboxUnknown, 2)
	beforeReconcile := lookups.Load()
	deliver("unknown", githubOutboxUnknownCode, githubOutboxUnknown, 2)
	require.Greater(t, lookups.Load(), beforeReconcile)
	mode.Store(3)
	item.ID = "rejected"
	deliver("permanent_failure", errGitHubCredentialReuse.Error(), githubOutboxRejected, 2)
	mode.Store(4)
	item.ID = "provider-unavailable"
	deliver("unknown", githubOutboxUnknownCode, githubOutboxUnknown, 3)
	mode.Store(5)
	item.ID = "management-credential"
	deliver("permanent_failure", errGitHubManagementCredentialReuse.Error(), githubOutboxRejected, 3)
	mode.Store(1)
	deliver("permanent_failure", errGitHubManagementCredentialReuse.Error(), githubOutboxRejected, 3)
}

func TestGitHubOutboxLookupRequestDeadlines(t *testing.T) {
	const origin = "https://api.github.test"
	target := githubReplyTarget{Repository: "demo/project", SubjectType: "issue", Number: 42, SubjectID: "123"}
	marker := githubOutboxMarker("item")
	for _, scenario := range []string{"per request", "reconciliation budget", "caller deadline"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now()
			var limit time.Time
			evidence := githubOutboxEvidence{Target: target, Phase: githubOutboxUnknown, StartedAt: now}
			switch scenario {
			case "reconciliation budget":
				evidence.StartedAt = now.Add(-githubOutboxBudget + 10*time.Second)
				limit = evidence.StartedAt.Add(githubOutboxBudget)
			case "caller deadline":
				limit = now.Add(10 * time.Second)
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, limit)
				defer cancel()
			}
			var deadlines []time.Time
			var paths []string
			client := &http.Client{Transport: githubOutboxTestTransport(func(request *http.Request) (*http.Response, error) {
				deadline, ok := request.Context().Deadline()
				require.True(t, ok)
				deadlines = append(deadlines, deadline)
				paths = append(paths, request.URL.RequestURI())
				header := make(http.Header)
				var body string
				switch request.URL.Path {
				case "/repos/demo/project/issues/42":
					body = `{"id":123,"number":42}`
				case target.discussionPath():
					if request.URL.Query().Get("page") == "1" {
						body = `[]`
						header.Set("Link", "<"+origin+target.discussionPath()+`?per_page=100&page=2>; rel="next"`)
					} else {
						body = `[{"id":815,"html_url":"https://github.com/demo/project/issues/42#issuecomment-815","body":"` + marker + `","user":{"id":1}}]`
					}
				default:
					t.Fatalf("unexpected GitHub request %s", request.URL)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			adapter := githubTrigger{config: githubConfig{AccountID: "1"}, api: &githubAPI{origin: origin, http: client}}
			item := githubOutboxItem{ID: "item"}
			page, lookupErr, storeErr := adapter.lookupOutbox(ctx, item, target, evidence, githubOutboxScan{})
			require.NoError(t, lookupErr)
			require.NoError(t, storeErr)
			require.Zero(t, page.comment.ID)
			require.Equal(t, 2, page.next.page)
			require.Len(t, paths, 2)
			page, lookupErr, storeErr = adapter.lookupOutbox(ctx, item, target, evidence, adapter.outboxScans[item.ID])
			require.NoError(t, lookupErr)
			require.NoError(t, storeErr)
			require.EqualValues(t, 815, page.comment.ID)
			require.Equal(t, []string{
				"/repos/demo/project/issues/42",
				target.discussionPath() + "?per_page=100&page=1",
				"/repos/demo/project/issues/42",
				target.discussionPath() + "?per_page=100&page=2",
			}, paths)
			if limit.IsZero() {
				require.True(t, deadlines[1].After(deadlines[0]), "first page must get a fresh request deadline")
				require.True(t, deadlines[3].After(deadlines[2]), "second page must get a fresh request deadline")
			} else {
				require.Equal(t, []time.Time{limit, limit, limit, limit}, deadlines)
			}
		})
	}
}

func TestGitHubOutboxResumesOnlyUnchangedScans(t *testing.T) {
	const origin = "https://api.github.test"
	for _, scenario := range []string{"unchanged", "target changed", "Core receipt changed", "local evidence changed", "scan expired"} {
		t.Run(scenario, func(t *testing.T) {
			target := githubReplyTarget{Repository: "demo/project", SubjectType: "issue", Number: 42, SubjectID: "123"}
			pending := githubOutboxState{Status: "pending"}
			item := githubOutboxItem{ID: "item", githubOutboxState: pending}
			var evidence githubOutboxEvidence
			client := &http.Client{Transport: githubOutboxTestTransport(func(request *http.Request) (*http.Response, error) {
				header := make(http.Header)
				body := `{"id":` + target.SubjectID + `,"number":42}`
				if request.URL.Path == target.discussionPath() {
					body = `[]`
					if request.URL.Query().Get("page") == "1" {
						body = `[{"body":"` + githubOutboxMarker(item.ID) + `"}]`
						header.Set("Link", "<"+origin+target.discussionPath()+`?per_page=100&page=2>; rel="next"`)
					}
				}
				return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			adapter := githubTrigger{config: githubConfig{AccountID: "1"}, api: &githubAPI{origin: origin, http: client}}
			page, lookupErr, storeErr := adapter.lookupOutbox(t.Context(), item, target, evidence, githubOutboxScan{})
			require.NoError(t, lookupErr)
			require.NoError(t, storeErr)
			require.Equal(t, githubCommentCursor{page: 2, incomplete: true}, page.next)
			scan := adapter.outboxScans[item.ID]
			switch scenario {
			case "target changed":
				target.SubjectID = "456"
			case "Core receipt changed":
				item.Receipt = &githubOutboxReceipt{Uncertain: true}
			case "local evidence changed":
				evidence = githubOutboxEvidence{Target: target, Phase: githubOutboxUnknown, StartedAt: time.Now()}
			case "scan expired":
				scan.deadline = time.Now().Add(-time.Second)
			}
			page, lookupErr, storeErr = adapter.lookupOutbox(t.Context(), item, target, evidence, scan)
			require.NoError(t, storeErr)
			if scenario == "unchanged" {
				require.ErrorContains(t, lookupErr, "github_invalid_matching_comment")
				return
			}
			require.NoError(t, lookupErr)
			require.Equal(t, githubCommentCursor{page: 2, incomplete: true}, page.next)
		})
	}
}

func TestGitHubOutboxRestartPreservesInboundState(t *testing.T) {
	config := githubConfig{AccountID: "1", DatabasePath: filepath.Join(t.TempDir(), "github.sqlite")}
	identity := githubDatabaseIdentity()
	old, closeOld, err := triggerdb.Open(t.Context(), config.DatabasePath, identity, githubSchema)
	require.NoError(t, err)
	t.Cleanup(closeOld)
	_, err = old.ExecContext(t.Context(), `INSERT INTO github_repositories (account_id, name, accepted) VALUES ('1', 'demo/project', 7)`)
	require.NoError(t, err)
	closeOld()

	store, closeDB, err := openGitHubStore(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(closeDB)
	var version int
	require.NoError(t, store.db.QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&version))
	require.Equal(t, 8, version)
	status, err := store.readStatus(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 7, status.Repositories["demo/project"].Accepted)
	require.Equal(t, githubOutboxStatus{}, status.Outbox)
}
