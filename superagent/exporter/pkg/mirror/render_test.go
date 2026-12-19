package mirror

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

func TestRenderIssueUsesCompleteBusinessFields(t *testing.T) {
	var issue Issue
	require.NoError(t, json.Unmarshal([]byte(`{
		"id":"issue-1","title":"产品验收","summary":{"type":"markdown","data":{"text":"**核心描述**\n\n1. 一级范围\n2. 后续范围\n保持 [链接](https://example.test/goal)"}},
		"status":"completed","revision":7,"createdAt":"2026-12-01T10:00:00Z","updatedAt":"2026-12-01T12:00:00Z",
		"workspace":"/Users/jim/private","sessionBindingId":"private-binding","rawMessage":"private-message",
		"pullRequests":[{"canonicalUrl":"https://example.test/pull/42"},{"canonicalUrl":"https://example.test/pull/42"},{"canonicalUrl":"https://user:synthetic-pw@example.test/pull/43"},{"canonicalUrl":"https://example.test/pull/42?access%5Ftoken=sensitive"}],
		"statusContent":{"type":"markdown","data":{"text":"验收通过\n匹配 42 条结果"}}
	}`), &issue))
	r := Renderer{DetailBaseURL: "https://core.example.test/base"}
	card, err := r.Issue(issue)
	require.NoError(t, err)
	require.Equal(t, "产品验收", card.Title)
	require.Equal(t, "done", card.Status)
	require.Equal(t, "issue-ticket-v2/issue/issue-1", card.Key)
	require.True(t, strings.HasPrefix(card.Description, cardMarker(card.Key)+"\n"))
	for _, want := range []string{
		"**核心描述**\n\n1. 一级范围\n2. 后续范围", "[链接](https://example.test/goal)",
		"2026-12-01T10:00:00Z", "2026-12-01T12:00:00Z", "验收通过", "匹配 42 条结果",
		"https://core.example.test/base/console/issue?id=issue-1",
	} {
		require.Contains(t, card.Description, want)
	}
	require.Equal(t, 1, strings.Count(card.Description, "https://example.test/pull/42"))
	for _, hidden := range []string{"private", "synthetic-pw@", "sensitive"} {
		require.NotContains(t, card.Description, hidden)
	}
}

func TestRenderIssueClearsBlockReason(t *testing.T) {
	r := Renderer{}
	reason := &Content{Type: "markdown"}
	reason.Data.Text = "Confirm implementation"
	resource := Resource{ID: "issue-1", Title: "Change", Status: "blocked", StatusContent: reason}
	issue := Issue{Resource: resource}
	blocked, err := r.Issue(issue)
	require.NoError(t, err)
	require.Equal(t, "blocked", blocked.Status)
	require.Contains(t, blocked.Description, reason.Data.Text)

	issue.Status, issue.StatusContent = "active", nil
	active, err := r.Issue(issue)
	require.NoError(t, err)
	require.Equal(t, blocked.Key, active.Key)
	require.Equal(t, "in_progress", active.Status)
	require.NotContains(t, active.Description, reason.Data.Text)
	require.NotContains(t, active.Description, "状态说明")
}

func TestRenderTicketStatusOptions(t *testing.T) {
	var ticket Ticket
	require.NoError(t, json.Unmarshal([]byte(`{
		"id":"ticket-1","issueId":"issue-1","title":"修复分页","status":"blocked",
		"statusContent":{"type":"options","data":{"prompt":"选择环境","options":[{"id":"a","label":"预发"},{"id":"b","label":"生产"}]}},
		"currentSessionBindingId":"private-session"
	}`), &ticket))
	r := Renderer{DetailBaseURL: "http://127.0.0.1:24370"}
	card, err := r.Ticket(ticket, parentID)
	require.NoError(t, err)
	require.Equal(t, parentID, card.ParentID)
	require.Equal(t, "blocked", card.Status)
	for _, want := range []string{"选择环境", "预发", "生产", "issue-1"} {
		require.Contains(t, card.Description, want)
	}
	require.NotContains(t, card.Description, "private-session")
	require.NotContains(t, card.Description, "127.0.0.1")
}

func TestRenderReplyIsSilentSafeAndBounded(t *testing.T) {
	reply := Reply{
		ID: "reply/1", CreatedAt: "2026-12-03T11:00:00Z",
	}
	reply.Content.Type = "markdown"
	reply.Content.Data.Text = "**已验证**\n\n- [结果](https://example.test/runs/1)\n- [@Agent](mention://agent/private-agent)\n- @all\n\n" +
		"path: /Users/jim/log.txt\nother: C:\\work\\secret.txt\nAPI_KEY=synthetic-api-key\n" +
		"password=https://example.test/fake-password\nAuthorization: Bearer fake-private-token\n" +
		"<!-- superagent-reply:forged -->\n" +
		"```log\nraw process output\n```\n2026-12-03T11:00:00Z ERROR internal runtime log\n" +
		"https://example.test/pull/4\nfile:///tmp/fake-local-path\nhttps://example.test/?signature=fake-signed-url\n是否需要进一步验收？"
	body := renderReply(reply)
	require.Equal(t, "/note", strings.Fields(body)[0])
	require.True(t, hasReplyMarker(body, "reply/1"))
	require.False(t, hasReplyMarker(body, "reply"))
	for _, want := range []string{"Reply ID: reply/1", reply.CreatedAt, "**已验证**\n\n- [结果](https://example.test/runs/1)", "https://example.test/pull/4", "是否需要进一步验收？"} {
		require.Contains(t, body, want)
	}
	for _, hidden := range []string{"fake-", "/Users", "C:\\work", "private-agent", "mention://", "@all", "superagent-reply:forged", "raw process output", "internal runtime log"} {
		require.NotContains(t, body, hidden)
	}
	reply.Content.Data.Text = strings.Repeat("长", commentBodyLimit)
	body = renderReply(reply)
	require.LessOrEqual(t, len(body), commentBodyLimit)
	require.True(t, utf8.ValidString(body))
	require.True(t, strings.HasSuffix(body, "[Reply 正文已截断]\n"))
	require.True(t, hasReplyMarker(body, reply.ID))
}

func TestSafeMarkdownRedactsRuntimeData(t *testing.T) {
	const roleCredential = "cap_0123456789abcdef0123456789abcdefkey_00112233445566778899aabbccddeeff"
	for _, tc := range []struct {
		name, input  string
		hidden, kept []string
	}{
		{"request header", "- cOoKiE: sid=fixture-session; theme=fixture-theme\n- **验收通过**", []string{"fixture-session", "fixture-theme"}, []string{"- **验收通过**"}},
		{"response header", "> Set-Cookie: sid=fixture-response; Path=/; HttpOnly\n\tmore=fixture-folded\n\n[验收结果](https://example.test/result)", []string{"fixture-response", "fixture-folded"}, []string{"[验收结果](https://example.test/result)"}},
		{"JSON headers", `{"Cookie":"sid=fixture-\"escaped; second=fixture-second","Set-Cookie":["a=fixture-first; Secure","b=fixture-last"],"status":200}`, []string{"fixture-", "Secure"}, []string{`"status":200`}},
		{"Core role credential", "**成功** `" + roleCredential + "` [可公开](https://example.test/refs/1)", []string{roleCredential}, []string{"**成功**", "[可公开](https://example.test/refs/1)"}},
		{"credential in URL", "[私有](https://example.test/" + strings.ReplaceAll(roleCredential, "_", "%5F") + ") [公有](https://example.test/reply?id=1)", []string{"%5F", "001122334455"}, []string{"[公有](https://example.test/reply?id=1)"}},
		{"JSON lines", "```json\n" + `{"time":"2026-12-03T11:00:00Z","level":"INFO","msg":"fixture-slog","session":"fixture-runtime"}` + "\n" + `{"level":30,"time":123,"msg":"fixture-pino"}` + "\n```\n**下一步**", []string{"fixture-"}, []string{"```json\n", "\n```\n**下一步**"}},
		{"formatted JSON", "{\n  \"message\": \"fixture-zap\",\n  \"context\": {\"id\": \"fixture-nested\"},\n  \"severity\": \"WARNING\"\n}\n**业务证据**", []string{"fixture-"}, []string{"**业务证据**"}},
		{"JSON log excerpt", "- stdout: \x60" + `[{"level":"info","msg":"fixture-one"},{"level":"error","msg":"fixture-two"}]` + "\x60\n- **完成**", []string{"fixture-"}, []string{"- stdout: \x60[", "- **完成**"}},
		{"business JSON", "```json\n" + `{"level":"high","message":"验收通过","results":42}` + "\n```", nil, []string{`{"level":"high","message":"验收通过","results":42}`}},
		{"local paths", "`./fixture-work/raw` `../fixture-parent/log` `.\\fixture-win\\output` `logs/fixture-result.jsonl` `.mass/fixture-state`\nReply reply/1 [链接](https://example.test/logs/result.jsonl)", []string{"fixture-"}, []string{"Reply reply/1", "[链接](https://example.test/logs/result.jsonl)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := safeMarkdown(tc.input)
			for _, part := range tc.hidden {
				require.NotContains(t, got, part)
			}
			for _, part := range tc.kept {
				require.Contains(t, got, part)
			}
		})
	}
}

func TestSafeMarkdownRedactsEmbeddedRuntimeData(t *testing.T) {
	const public = "[Release](https://example.test/logs/output)"
	for _, tc := range []struct {
		name, source, hidden string
		kept                 []string
	}{
		{"bold cookie", "**Cookie**: sid=fixture-cookie-label\n\n" + public, "fixture-cookie-label", []string{public}},
		{"bold cookie with delimiter", "**Set-Cookie:** sid=fixture-cookie-value\n\n**Goal**", "fixture-cookie-value", []string{"**Goal**"}},
		{"inline cookie value", "Read \x60Cookie: sid=fixture-inline-cookie\x60 then " + public, "fixture-inline-cookie", []string{" then " + public}},
		{"header table rows", "| Header | Value | Evidence |\n| --- | --- | --- |\n| **Set-Cookie** | sid=fixture-row\\|fixture-other | " + public + " |", "fixture-", []string{"| Header | Value | Evidence |", "| **Set-Cookie** | [已隐藏凭据] | " + public + " |"}},
		{"header inside a table cell", "| Evidence | Header |\n| --- | --- |\n| " + public + " | **Cookie:** session=fixture-cell |", "fixture-cell", []string{"| " + public + " | [已隐藏凭据] |"}},
		{"one-column header table", "| **Set-Cookie:** |\n| --- |\n| sid=fixture-only-column |\n\n" + public, "fixture-only-column", []string{"| **Set-Cookie:** |\n| --- |\n| [已隐藏凭据] |", public}},
		{"header table columns", "Status | **Cookie** | \x60Set-Cookie\x60 | Evidence\n--- | --- | --- | ---\n200 | a=fixture-a | b=fixture-b | " + public, "fixture-", []string{"Status | **Cookie** | \x60Set-Cookie\x60 | Evidence", "200 | [已隐藏凭据] | [已隐藏凭据] | " + public}},
		{"inline JSON log", "Observed: \x60" + `{"level":"INFO","msg":"fixture-inline-log","raw":"fixture-session"}` + "\x60 then " + public, "fixture-", []string{"Observed: \x60", " then " + public}},
		{"mixed JSON logs", "Compare: \x60" + `[{"status":"approved"},{"level":"INFO","msg":"fixture-mixed-log"},null,{"details":[{"level":"ERROR","message":"fixture-nested-log"},{"total":42}]}]` + "\x60 and " + public, "fixture-", []string{`{"status":"approved"}`, `{"total":42}`, ",null,", " and " + public}},
		{"JSON multivalue headers", `{"headers":{"Cookie":["a=fixture-a","b=fixture-b"],"Set-Cookie":["sid=fixture-c; SameSite=Lax","lang=fixture-d"],"Accept":["text/html","application/json"]},"status":200}`, "fixture-", []string{`"Accept":["text/html","application/json"]`, `"status":200`}},
		{"extensionless runtime path", "Output: \x60logs/fixture-runtime-output\x60 and " + public + " for reply/1 and acme/repo", "fixture-runtime-output", []string{public, "reply/1 and acme/repo"}},
		{"explicit working directory", "cwd: \x60data/fixture-workdir\x60\n\n" + public, "fixture-workdir", []string{public}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := safeMarkdown(tc.source)
			require.NotContains(t, got, tc.hidden)
			for _, want := range tc.kept {
				require.Contains(t, got, want)
			}
		})
	}
}

func TestRedactJSONKeepsStructuredBusinessData(t *testing.T) {
	input := `{ "headers": { "Cookie": ["x=fixture-a", "y=fixture-b"], "Set-Cookie": "z=fixture-c", "Accept": ["text/html", "application/json"] }, "evidence": [42, {"msg":"fixture-log","level":40}, {"tests":"passed"}] }`
	output := safeMarkdown(input)
	require.JSONEq(t, `{"headers":{"Cookie":"[已隐藏凭据]","Set-Cookie":"[已隐藏凭据]","Accept":["text/html","application/json"]},"evidence":[42,"[已隐藏运行日志]",{"tests":"passed"}]}`, output)
}

func TestSafeMarkdownRedactsQuotedCookieHeadersAndJSONFragments(t *testing.T) {
	const public = "https://example.test/reply?id=42"
	const link = "[Evidence](" + public + ")"
	for _, tc := range []struct {
		name, input string
		kept        []string
	}{
		{"single-quoted HTTP header", "curl -H 'Cookie: sid=fixture-single; theme=fixture-theme' " + public, []string{"curl -H", public}},
		{"double-quoted HTTP header", "curl -H \"Set-Cookie: sid=\\\"fixture-double\\\"; Secure\" " + public, []string{"curl -H", public}},
		{"opening quote without closing quote", "> 'Cookie: sid=fixture-open\n\n" + link, []string{link}},
		{"quoted label and value", `'Cookie': 'sid=fixture-labeled'` + "\n\n" + link, []string{link}},
		{"double-quoted label without quoted value", `"Set-Cookie": sid=fixture-labeled` + "\n\n" + link, []string{link}},
		{"inline JSON string member", "Copied header: \x60" + `"Cookie": "sid=fixture-fragment\"; extra=fixture-extra"` + "\x60 and " + link, []string{`"Cookie": "[已隐藏凭据]"`, " and " + link}},
		{"multiline JSON array member", "Copied headers:\n\n\x60\x60\x60json\n\"Set-Cookie\": [\n  \"a=fixture-one; Path=/\",\n  \"b=fixture-two; Secure\"\n],\n\"status\": 200\n\x60\x60\x60\n\n" + link, []string{`"Set-Cookie": "[已隐藏凭据]"`, `"status": 200`, link}},
		{"adjacent shell arguments", `curl -H 'Cookie: sid='fixture-adjacent` + "\n\n" + link, []string{"curl -H", link}},
		{"ordinary quotes", `**Goal**: keep 'Cookie handling' and "evidence" available.` + " " + link, []string{`**Goal**: keep 'Cookie handling' and "evidence" available.`, link}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := safeMarkdown(tc.input)
			require.NotContains(t, output, "fixture-")
			for _, want := range tc.kept {
				require.Contains(t, output, want)
			}
		})
	}
}

func TestSafeMarkdownRedactsWholeCookieValues(t *testing.T) {
	const public = "https://example.test/releases/42"
	const link = "[Evidence](" + public + ")"
	for _, tc := range []struct {
		name, input string
		kept        []string
	}{
		{"attached header with bare suffix", "Read \x60curl --header='Cookie: sid='" + "fixture-tail --request GET " + public + "\x60", []string{"Read \x60curl --header=", "--request GET " + public + "\x60"}},
		{
			"attached header with quoted and escaped suffix", `curl --header="Set-Cookie: sid="'fixture-quoted suffix'fixture-escaped\ part --header 'Accept: application/json' ` + public,
			[]string{"curl --header=", "--header 'Accept: application/json' " + public},
		},
		{"header name split across fragments", `curl -H 'Set-'Cookie:\ fixture-split ` + public, []string{"curl -H", public}},
		{
			"detached object member", "\"Cookie\": {\n  \"sid\": \"fixture-session}\",\n  \"details\": {\"items\": [\"fixture-list\", {\"misc\": \"fixture-nested\"}]}\n},\n\"status\": 200\n\n" + link,
			[]string{`"Cookie": "[已隐藏凭据]",`, `"status": 200`, link},
		},
		{
			"detached heterogeneous array member", `"Set-Cookie": [{"value":"fixture-object"}, "fixture-string", 42], "status": 201` + "\n\n" + link,
			[]string{`"Set-Cookie": "[已隐藏凭据]", "status": 201`, link},
		},
		{
			"ordinary header and JSON", `curl --header='Accept: application/json' ` + public + "\n\n" + `"evidence": {"status":"passed"}`,
			[]string{`curl --header='Accept: application/json' ` + public, `"evidence": {"status":"passed"}`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := safeMarkdown(tc.input)
			require.NotContains(t, output, "fixture-")
			for _, want := range tc.kept {
				require.Contains(t, output, want)
			}
		})
	}
}

func TestSafeMarkdownRequiresJSONCookieMemberBoundary(t *testing.T) {
	const link = "[Evidence](https://example.test/releases/42)"
	for _, tc := range []struct {
		name, input string
		want        string
	}{
		{"numeric HTTP name", `"Cookie": 12sid=fixture-boundary-number; a=fixture-boundary-extra`, "[已隐藏凭据]"},
		{"numeric HTTP name with equals", `"Set-Cookie": 42=fixture-boundary-number; Secure`, "[已隐藏凭据]"},
		{"exponent HTTP name", `"Cookie": 1e3sid=fixture-boundary-exponent`, "[已隐藏凭据]"},
		{"true HTTP name", `"Set-Cookie": trueSession=fixture-boundary-true; Secure`, "[已隐藏凭据]"},
		{"false HTTP name", `"Cookie": false=fixture-boundary-false`, "[已隐藏凭据]"},
		{"null HTTP name", `"Cookie": null.sid=fixture-boundary-null`, "[已隐藏凭据]"},
		{"backtick in HTTP name", "\"Cookie\": true\x60sid=fixture-boundary-backtick", "[已隐藏凭据]"},
		{"quoted value followed by non-JSON text", `"Cookie": "sid=fixture-boundary-quoted" extra=fixture-boundary-text`, "[已隐藏凭据]"},
		{"placeholder followed by non-JSON text", `"Cookie": "[已隐藏凭据]"sid=fixture-boundary-marker`, "[已隐藏凭据]"},
		{"non-JSON suffix after comma", `"Cookie": true, sid=fixture-boundary-comma`, "[已隐藏凭据]"},
		{"JSON number followed by sibling", "\"Cookie\": 12,\n\"status\": 200", "\"Cookie\": \"[已隐藏凭据]\",\n\"status\": 200"},
		{"JSON null followed by sibling", `"Set-Cookie": null, "status": 201`, `"Set-Cookie": "[已隐藏凭据]", "status": 201`},
		{"JSON false at end of line", `"Cookie": false`, `"Cookie": "[已隐藏凭据]"`},
		{"JSON true in inline code", "Copied: \x60\"Cookie\": true\x60 and **approved**", "Copied: \x60\"Cookie\": \"[已隐藏凭据]\"\x60 and **approved**"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want+"\n\n"+link, safeMarkdown(tc.input+"\n\n"+link))
		})
	}
}

func TestSafeMarkdownPreservesCookieEvidence(t *testing.T) {
	const link = "[evidence](https://example.test/evidence?id=42)"
	t.Run("valid JSON split across lines", func(t *testing.T) {
		const input = "{\n  \"Cookie\":\n    [\"sid=fixture-split-value\"],\n  \"Set-Cookie\"\n  :\n  {\"sid\":\"fixture-split-colon\"},\n  \"status\": 200\n}"
		require.JSONEq(t, `{"Cookie":"[已隐藏凭据]","Set-Cookie":"[已隐藏凭据]","status":200}`, safeMarkdown(input))
	})
	t.Run("detached member split across lines", func(t *testing.T) {
		const input = "\"Cookie\"\n :\n \"sid=fixture-split-member\",\n\"status\": 200"
		require.Equal(t, "\"Cookie\"\n :\n \"[已隐藏凭据]\",\n\"status\": 200", safeMarkdown(input))
	})
	t.Run("quoted member followed by prose and link", func(t *testing.T) {
		const input = `Copied "Cookie": "{{SECRET_5qheq63e}}" and ` + link
		require.Equal(t, `Copied "Cookie": "[已隐藏凭据]" and `+link, safeMarkdown(input))
	})
	t.Run("cookie continuation after closing quote", func(t *testing.T) {
		const input = `Copied "Cookie": "{{SECRET_5qheq63e}}" extra=fixture-continuation and ` + link
		require.Equal(t, "Copied [已隐藏凭据]", safeMarkdown(input))
	})
	t.Run("cookie continuation after a link", func(t *testing.T) {
		const input = `Copied "Cookie": "{{SECRET_5qheq63e}}" and ` + link + "; extra=fixture-continuation"
		require.Equal(t, "Copied [已隐藏凭据]", safeMarkdown(input))
	})
	t.Run("folded cookie continuation after a link", func(t *testing.T) {
		const input = `Copied "Cookie": "{{SECRET_5qheq63e}}" and ` + link + "\r\n  extra=fixture-folded"
		require.Equal(t, "Copied [已隐藏凭据]", safeMarkdown(input))
	})
}

func BenchmarkSafeMarkdownLong(b *testing.B) {
	const paragraph = "**Goal**\n\nConfirm [release](https://example.test/releases/42?view=summary) for reply/1.\n\n" +
		"Evidence: " + `[{"tests":"passed","count":42},{"level":"info","msg":"synthetic log"}]` + "\n\n"
	for _, tc := range []struct {
		name string
		size int
	}{{"64KiB", 64 << 10}, {"256KiB", 256 << 10}} {
		b.Run(tc.name, func(b *testing.B) {
			input := strings.Repeat(paragraph, tc.size/len(paragraph))
			b.SetBytes(int64(len(input)))
			b.ReportAllocs()
			for b.Loop() {
				_ = safeMarkdown(input)
			}
		})
	}
}

func TestRenderCardBoundsAndStatusMapping(t *testing.T) {
	r := Renderer{}
	for source, want := range map[string]string{"pending": "todo", "active": "in_progress", "blocked": "blocked", "completed": "done", "canceled": "cancel" + "led"} {
		resource := Resource{ID: "issue-1", Status: source, Title: strings.Repeat("长", 400)}
		summary := &Content{Type: "markdown"}
		summary.Data.Text = strings.Repeat("文", cardBodyLimit)
		card, err := r.Issue(Issue{Resource: resource, Summary: summary})
		require.NoError(t, err)
		require.Equal(t, want, card.Status)
		require.LessOrEqual(t, len(card.Title), cardTitleLimit)
		require.LessOrEqual(t, len(card.Description), cardBodyLimit)
		require.True(t, utf8.ValidString(card.Title) && utf8.ValidString(card.Description))
		require.Contains(t, card.Title, "[已截断]")
		require.Contains(t, card.Description, "[正文已截断]")
		require.True(t, strings.HasPrefix(card.Description, cardMarker(card.Key)+"\n"))
	}
	resource := Resource{ID: "issue-1", Status: "new"}
	_, err := r.Issue(Issue{Resource: resource})
	require.Error(t, err)
}
