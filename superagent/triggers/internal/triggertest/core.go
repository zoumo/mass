package triggertest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
	"github.com/zoumo/mass/superagent/triggers/internal/trigger"
)

const roleMCPVersion = "2026-07-28"

type CoreFixture struct {
	t                *testing.T
	Dir, Binary      string
	Endpoint, config string
	home             string
	mcpFiles         string
	RoleToken        string
	started          time.Time
	Core             *Process
}

func NewCoreFixture(t *testing.T, clock bool) *CoreFixture {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &CoreFixture{t: t, Dir: dir, home: t.TempDir(), Binary: CorePath(t), started: time.Now().UTC()}
	if clock {
		f.Binary = os.Getenv("SUPERAGENT_CORE_CLOCK")
		if f.Binary == "" {
			t.Fatal("SUPERAGENT_CORE_CLOCK must name the instrumented Core built by corebuild")
		}
		f.Advance(0)
	}
	boundary := corefixture.NewRouteBoundaryWithRuntime(t, "fixture", "test-runtime")
	boundary.Driver.AllowResume = true
	dataDir := filepath.Join(f.Dir, "data")
	massdTokenFile := filepath.Join(f.Dir, "test-massd")
	SeedCoreTriggerToken(t, dataDir)
	Write(t, massdTokenFile, []byte("test-only-massd-token"))
	f.config = filepath.Join(f.Dir, "core.yaml")
	f.mcpFiles = filepath.Join(f.Dir, "data", "mcp-files")
	Write(t, f.config, fmt.Appendf(nil, `dataDir: %q
listen: %q
massd:
  endpoint: %q
  tokenFile: %q
sessions:
  namespace: trigger-fixture
  router:
    workspace: %q
    runtimeRef: test-runtime
    model: test-model
  issue:
    runtimeRef: test-runtime
    model: test-model
  ticket:
    templates:
      - name: default
        runtimeRef: test-runtime
        model: test-model
        description: Fixture Ticket template
`, dataDir, FreeAddress(t),
		boundary.URL, massdTokenFile, f.Dir))
	f.StartCore(clock)
	return f
}

func SeedCoreTriggerToken(t *testing.T, dataDir string) {
	t.Helper()
	dir := filepath.Join(dataDir, "credentials")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	Write(t, filepath.Join(dir, "triggers.token"), []byte(Token))
}

func (f *CoreFixture) WaitRoleToken(role, ownerID string) string {
	f.t.Helper()
	var token string
	Wait(f.t, role+" ready HTTP MCP binding", func() bool {
		paths, _ := filepath.Glob(filepath.Join(f.mcpFiles, "*.env"))
		for _, path := range paths {
			data, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			line, prefixed := strings.CutPrefix(string(data), "AUTHORIZATION='Bearer ")
			candidate, suffixed := strings.CutSuffix(line, "'\n")
			if !prefixed || !suffixed || candidate == "" {
				continue
			}
			var response struct {
				Result struct {
					Meta struct {
						Binding struct{ Role, OwnerID, State string } `json:"mass.dev/session-binding"`
					} `json:"_meta"`
				}
			}
			status := requestMCP(f.t, f.Endpoint+"/apis/mcp/"+role, candidate, "server/discover", map[string]any{}, &response)
			binding := response.Result.Meta.Binding
			if status == http.StatusOK && binding.Role == role && binding.OwnerID == ownerID && binding.State == "ready" {
				token = candidate
				return true
			}
		}
		return false
	})
	return token
}

func (f *CoreFixture) StartCore(clock bool) {
	env := []string{"HOME=" + f.home}
	if clock {
		env = append(env, "SUPERAGENT_TEST_OUTBOX_CLOCK="+filepath.Join(f.Dir, "clock"))
	}
	p := Start(f.t, f.Binary, []string{"core", "serve", "--config", f.config}, env)
	f.Endpoint = p.Endpoint(f.t, "endpoint")
	f.Core = p
	f.RoleToken = f.WaitRoleToken("router", "")
}

func (f *CoreFixture) Advance(seconds int) {
	Write(f.t, filepath.Join(f.Dir, "clock"), []byte(f.started.Add(time.Duration(seconds)*time.Second).Format(time.RFC3339Nano)))
}

func Write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path+".next", data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".next", path); err != nil {
		t.Fatal(err)
	}
}

func (f *CoreFixture) Proxy(hook func(http.ResponseWriter, *http.Request) bool, after func(*http.Response) error) *httptest.Server {
	f.t.Helper()
	target, err := url.Parse(f.Endpoint)
	if err != nil {
		f.t.Fatal(err)
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(req *httputil.ProxyRequest) {
			req.SetURL(target)
		},
		ModifyResponse: after,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			w.WriteHeader(http.StatusBadGateway)
		},
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hook == nil || !hook(w, r) {
			proxy.ServeHTTP(w, r)
		}
	}))
	f.t.Cleanup(s.Close)
	return s
}

func Request(t *testing.T, method, endpoint, path, token string, body, result any) int {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), method, endpoint+path, &buf)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	res, err := trigger.HTTPClient(2 * time.Second).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if result != nil && json.NewDecoder(res.Body).Decode(result) != nil {
		t.Fatalf("invalid fixture response to %s %s", method, path)
	}
	return res.StatusCode
}

func requestMCP(t *testing.T, endpoint, token, method string, params map[string]any, result any) int {
	t.Helper()
	params["_meta"] = mcp.Meta{
		mcp.MetaKeyProtocolVersion:    roleMCPVersion,
		mcp.MetaKeyClientCapabilities: mcp.ClientCapabilities{},
		mcp.MetaKeyClientInfo:         mcp.Implementation{Name: "trigger-fixture", Version: "1"},
	}
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params}); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, &body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", roleMCPVersion)
	req.Header.Set("Mcp-Method", method)
	if method == "tools/call" {
		req.Header.Set("Mcp-Name", params["name"].(string))
	}
	res, err := trigger.HTTPClient(2 * time.Second).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if result != nil && json.NewDecoder(res.Body).Decode(result) != nil {
		t.Fatalf("invalid fixture response to Role MCP %s", method)
	}
	return res.StatusCode
}

func CallRoleTool[T any](t *testing.T, endpoint, token, name string, arguments any) T {
	t.Helper()
	var reply struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      int             `json:"id"`
		Error   json.RawMessage `json:"error"`
		Result  struct {
			IsError           bool            `json:"isError"`
			StructuredContent json.RawMessage `json:"structuredContent"`
		} `json:"result"`
	}
	status := requestMCP(t, endpoint, token, "tools/call", map[string]any{"name": name, "arguments": arguments}, &reply)
	if status != http.StatusOK || reply.JSONRPC != "2.0" || reply.ID != 1 || len(reply.Error) != 0 || reply.Result.IsError {
		t.Fatalf("Role MCP %s failed: HTTP %d, RPC error %s, tool result %s", name, status, reply.Error, reply.Result.StructuredContent)
	}
	var result T
	if err := json.Unmarshal(reply.Result.StructuredContent, &result); err != nil {
		t.Fatalf("decode Role MCP %s structured result: %v", name, err)
	}
	return result
}

type routingEvent struct {
	Kind      string `json:"kind"`
	Recipient struct {
		IssueID string `json:"issue_id"`
	} `json:"recipient"`
}

func (f *CoreFixture) RoutingEvents(m map[string]any) []routingEvent {
	f.t.Helper()
	var page struct {
		Items []routingEvent `json:"items"`
	}
	path := "/apis/core/v1/internal-events?messageId=" + url.QueryEscape(m["id"].(string))
	if code := Request(f.t, "GET", f.Endpoint, path, "", nil, &page); code != http.StatusOK {
		f.t.Fatalf("read routing events: HTTP %d", code)
	}
	return page.Items
}

func ReadMessages(t *testing.T, endpoint string) []map[string]any {
	t.Helper()
	var page struct {
		Items []map[string]any `json:"items"`
	}
	code, raw := corefixture.Request(t, http.MethodGet, endpoint, "/apis/core/v1/trigger-messages?limit=200", "", nil)
	if code != http.StatusOK {
		t.Fatalf("Core Messages: HTTP %d", code)
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatal(err)
	}
	return page.Items
}

func (f *CoreFixture) AssertRouted(m map[string]any, want int) {
	f.t.Helper()
	events := f.RoutingEvents(m)
	if len(events) != want {
		f.t.Fatalf("routing events for %v: got %d want %d", m["sourceMessageId"], len(events), want)
	}
	for _, item := range events {
		if item.Kind != "route_request" {
			f.t.Fatalf("unexpected routing event kind: %s", item.Kind)
		}
	}
}
