// Package mirror renders Core business records and mirrors them through Multica.
package mirror

import (
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

type Resource struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Status    string `json:"status"`
	Revision  int    `json:"revision"`
	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
}

type Issue struct {
	Resource
	Description  string        `json:"description"`
	Goal         string        `json:"goal"`
	PullRequests []PullRequest `json:"pullRequests"`
	Completion   *Completion   `json:"completion"`
	Cancellation *Cancellation `json:"cancellation"`
}

type PullRequest struct {
	CanonicalURL string `json:"canonicalUrl"`
}

type Completion struct {
	Reason      string   `json:"reason"`
	Evidence    []string `json:"evidence"`
	CompletedAt string   `json:"completedAt"`
}

type Cancellation struct {
	Reason string `json:"reason"`
	At     string `json:"at"`
}

type Ticket struct {
	Resource
	IssueID      string        `json:"issueId"`
	Goal         string        `json:"goal"`
	GoalRevision int           `json:"goalRevision"`
	Blockers     []Blocker     `json:"blockers"`
	Completion   *Completion   `json:"completion"`
	Cancellation *Cancellation `json:"cancellation"`
	Reports      []Report      `json:"reports"`
}

type Blocker struct {
	Kind               string    `json:"kind"`
	Reason             string    `json:"reason"`
	DependencyTicketID string    `json:"dependencyTicketId"`
	Resolution         *struct{} `json:"resolution"`
}

type Report struct {
	ID           string   `json:"id"`
	GoalRevision int      `json:"goalRevision"`
	Kind         string   `json:"kind"`
	Summary      string   `json:"summary"`
	Details      string   `json:"details"`
	Evidence     []string `json:"evidence"`
	Questions    []string `json:"questions"`
	CreatedAt    string   `json:"createdAt"`
}

type Card struct {
	Key         string
	Title       string
	Description string
	Status      string
	ParentID    string
}

type Renderer struct {
	DetailBaseURL string
}

// SourceKey uses a distinct namespace for the Issue/Ticket model.
func SourceKey(kind, id string) string {
	return "issue-ticket-v2/" + kind + "/" + url.PathEscape(id)
}

func cardMarker(key string) string {
	return "<!-- superagent-export:" + key + " -->"
}

// HasSourceMarker checks the exact first line written on an exporter card.
func HasSourceMarker(description, key string) bool {
	line, _, _ := strings.Cut(description, "\n")
	return line == cardMarker(key)
}

// HasBoundSourceMarker also accepts the 08 format, but only after the caller
// has fetched the card UUID already stored in Core meta.
func HasBoundSourceMarker(description, key string) bool {
	if HasSourceMarker(description, key) {
		return true
	}
	line, _, _ := strings.Cut(description, "\n")
	legacy, ok := strings.CutPrefix(line, "<!-- superagent-export:issue-ticket-v1/")
	instance, suffix, split := strings.Cut(legacy, "/")
	resource, current := strings.CutPrefix(key, "issue-ticket-v2/")
	decoded, err := url.PathUnescape(instance)
	return ok && split && current && decoded != "" && err == nil &&
		url.PathEscape(decoded) == instance && suffix == resource+" -->"
}

func createMarker(attempt string) string {
	return "<!-- superagent-create:" + attempt + " -->"
}

func (c Card) ForCreate(attempt string) Card {
	first, rest, _ := strings.Cut(c.Description, "\n")
	c.Description = first + "\n" + createMarker(attempt) + "\n" +
		bounded(rest, cardBodyLimit-len(first)-len(createMarker(attempt))-2, "\n\n[正文已截断]\n")
	return c
}

func hasCreateMarker(description, key, attempt string) bool {
	_, rest, _ := strings.Cut(description, "\n")
	second, _, _ := strings.Cut(rest, "\n")
	return attempt != "" && HasSourceMarker(description, key) && second == createMarker(attempt)
}

func reportMarker(reportID string) string {
	return "<!-- superagent-report:" + url.PathEscape(reportID) + " -->"
}

func (r Renderer) Issue(issue Issue) (Card, error) {
	card, body, err := r.card("issue", issue.Resource, "")
	if err != nil {
		return Card{}, err
	}
	section(body, "描述", issue.Description)
	section(body, "目标", issue.Goal)
	var links []string
	seen := make(map[string]bool)
	for _, pr := range issue.PullRequests {
		if safeURL(pr.CanonicalURL) && !seen[pr.CanonicalURL] {
			links = append(links, "<"+pr.CanonicalURL+">")
			seen[pr.CanonicalURL] = true
		}
	}
	writeList(body, "已登记 PR", links)
	writeLifecycle(body, issue.Completion, issue.Cancellation)
	card.Description = bounded(body.String(), cardBodyLimit, "\n\n[正文已截断]\n")
	return card, nil
}

func (r Renderer) Ticket(ticket Ticket, parentID string) (Card, error) {
	if ticket.IssueID == "" || parentID == "" {
		return Card{}, errors.New("render Ticket requires a source Issue and target parent")
	}
	card, body, err := r.card("ticket", ticket.Resource, ticket.IssueID)
	if err != nil {
		return Card{}, err
	}
	card.ParentID = parentID
	fact(body, "需求版本", strconv.Itoa(ticket.GoalRevision))
	section(body, "当前需求", ticket.Goal)
	var blockers []string
	for _, blocker := range ticket.Blockers {
		if blocker.Resolution != nil {
			continue
		}
		label := safeMarkdown(blocker.Kind)
		if blocker.DependencyTicketID != "" {
			label += " · 依赖 " + safeMarkdown(blocker.DependencyTicketID)
		}
		blockers = append(blockers, label+"\n"+safeMarkdown(blocker.Reason))
	}
	writeList(body, "未解阻塞与依赖", blockers)
	writeLifecycle(body, ticket.Completion, ticket.Cancellation)
	card.Description = bounded(body.String(), cardBodyLimit, "\n\n[正文已截断]\n")
	return card, nil
}

func (r Renderer) card(kind string, source Resource, parent string) (Card, *strings.Builder, error) {
	if source.ID == "" {
		return Card{}, nil, errors.New("render card requires source ID")
	}
	status, err := targetStatus(source.Status)
	if err != nil {
		return Card{}, nil, err
	}
	key := SourceKey(kind, source.ID)
	title := strings.Join(strings.Fields(safeMarkdown(source.Title)), " ")
	if title == "" {
		title = safeMarkdown(source.ID)
	}
	card := Card{Key: key, Title: bounded(title, cardTitleLimit, " [已截断]"), Status: status}
	body := &strings.Builder{}
	body.WriteString(cardMarker(key) + "\n\n")
	fact(body, "源 ID", source.ID)
	fact(body, "父 Issue ID", parent)
	fact(body, "Core 状态", source.Status)
	fact(body, "创建时间", source.CreatedAt)
	fact(body, "更新时间", source.UpdatedAt)
	if detail := r.detailURL(kind, source.ID); detail != "" {
		body.WriteString("- 详情: <" + detail + ">\n")
	}
	return card, body, nil
}

func (r Renderer) detailURL(kind, id string) string {
	if !safeURL(r.DetailBaseURL) {
		return ""
	}
	u, err := url.Parse(r.DetailBaseURL)
	if err != nil || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	u.Path = path.Join(u.Path, "console", kind)
	u.RawQuery = url.Values{"id": {id}}.Encode()
	return u.String()
}

func renderReport(report Report) string {
	var body strings.Builder
	body.WriteString("/note\n\n" + reportMarker(report.ID) + "\n\n")
	fact(&body, "Report ID", report.ID)
	fact(&body, "需求版本", strconv.Itoa(report.GoalRevision))
	fact(&body, "类型", report.Kind)
	fact(&body, "提交时间", report.CreatedAt)
	section(&body, "摘要", report.Summary)
	section(&body, "详情", report.Details)
	writeList(&body, "证据", safeList(report.Evidence))
	writeList(&body, "问题", safeList(report.Questions))
	return bounded(body.String(), commentBodyLimit, "\n\n[Report 正文已截断]\n")
}

func writeLifecycle(body *strings.Builder, completion *Completion, cancellation *Cancellation) {
	if completion != nil {
		section(body, "完成与验收结论", completion.Reason)
		fact(body, "完成时间", completion.CompletedAt)
		writeList(body, "验收证据", safeList(completion.Evidence))
	}
	if cancellation != nil {
		section(body, "取消原因", cancellation.Reason)
		fact(body, "取消时间", cancellation.At)
	}
}

func section(body *strings.Builder, title, value string) {
	if value = strings.TrimSpace(safeMarkdown(value)); value != "" {
		body.WriteString("\n## " + title + "\n\n" + value + "\n")
	}
}

func fact(body *strings.Builder, name, value string) {
	if value = strings.Join(strings.Fields(safeMarkdown(value)), " "); value != "" {
		body.WriteString("- " + name + ": " + value + "\n")
	}
}

func writeList(body *strings.Builder, title string, values []string) {
	if len(values) == 0 {
		return
	}
	body.WriteString("\n## " + title + "\n\n")
	for _, value := range values {
		body.WriteString("- " + strings.ReplaceAll(strings.TrimSpace(value), "\n", "\n  ") + "\n")
	}
}

func safeList(values []string) []string {
	var result []string
	for _, value := range values {
		if value = strings.TrimSpace(safeMarkdown(value)); value != "" {
			result = append(result, value)
		}
	}
	return result
}

func targetStatus(status string) (string, error) {
	switch status {
	case "pending":
		return "todo", nil
	case "active":
		return "in_progress", nil
	case "blocked":
		return "blocked", nil
	case "completed":
		return "done", nil
	case "canceled":
		//nolint:misspell // Multica uses this wire value.
		return "cancelled", nil
	default:
		return "", errors.New("unsupported Core status")
	}
}

const (
	cardTitleLimit   = 240
	cardBodyLimit    = 16 * 1024
	commentBodyLimit = 64 * 1024
)

func bounded(value string, limit int, suffix string) string {
	if len(value) <= limit {
		return value
	}
	end := limit - len(suffix)
	for !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end] + suffix
}

var (
	//nolint:gocritic // Both fences must start a line, including after the multiline body.
	logBlock        = regexp.MustCompile("(?ms)^[ \\t]*(?:```|~~~)(?i:log|logs|console)[ \\t]*\\r?\\n.*?(?:^[ \\t]*(?:```|~~~)[ \\t]*(?:\\r?\\n|$)|$)")
	logLine         = regexp.MustCompile(`(?mi)^[ \t]*\[?\d{4}-\d{2}-\d{2}[T ][0-9:.+Z-]+\]?[ \t]+\[?(?:DEBUG|INFO|WARN(?:ING)?|ERROR|TRACE|FATAL)\b[^\r\n]*`)
	jsonLogStart    = regexp.MustCompile(`(?mi)^[ \t]*(?:>[ \t]*)?(?:[-+*][ \t]+)?(?:(?:stdout|stderr|log)[ \t]*[:=][ \t]*)?\x60?(\{[ \t\r\n]*"|\[[ \t\r\n]*\{)`)
	jsonLogLevel    = regexp.MustCompile(`(?i)^(?:"(?:trace|debug|info|notice|warn(?:ing)?|error|fatal|critical|panic)"|[1-6]0)$`)
	jsonCookie      = regexp.MustCompile(`(?i)("(?:set-)?cookie"[ \t\r\n]*:[ \t\r\n]*)(?:"(?:\\.|[^"\\])*"|\[[ \t\r\n]*(?:"(?:\\.|[^"\\])*"[ \t\r\n]*(?:,[ \t\r\n]*"(?:\\.|[^"\\])*"[ \t\r\n]*)*)?\])`)
	cookieHeader    = regexp.MustCompile(`(?mi)(^|[ \t(>])[\x60"'*]*(?:set-)?cookie[ \t]*[:=][^\r\n]*(?:\r?\n[ \t]+;?[ \t]*[A-Z0-9._-]+[ \t]*=[^\r\n]*)*`)
	urlCredential   = regexp.MustCompile(`(?i)\b(?:authorization|[A-Z0-9_-]*(?:token|password|secret|api[_-]?key|credential)[A-Z0-9_-]*)[\x60"']?[ \t]*[:=][ \t]*https?://[^\s<>()\x60"']+`)
	embeddedComment = regexp.MustCompile(`(?s)<!--.*?(?:-->|$)`)
	privateKey      = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)`)
	credential      = regexp.MustCompile(`(?i)\b(?:authorization|[A-Z0-9_-]*(?:token|password|secret|api[_-]?key|credential)[A-Z0-9_-]*)[\x60"']?\s*[:=]\s*(?:(?:bearer|basic)\s+)?(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s,;]+)|\b(?:bearer|sk-[a-z0-9_-]{8,}|gh[pousr]_[a-z0-9_]{8,}|github_pat_[a-z0-9_]{8,}|xox[baprs]-[a-z0-9-]{8,})\b(?:[ \t]+[a-z0-9._~+/-]+=*)?`)
	privateURI      = regexp.MustCompile(`(?i)(?:mention|file)://[^\s<>\x60)\]"']+`)
	plainMention    = regexp.MustCompile(`(^|[\s(])@([\pL\pN][\pL\pN_.-]*)`)
	httpURL         = regexp.MustCompile(`(?i)https?://[^\s<>()\x60"']+`)
	// For bare relative paths, require a hidden directory or a filename extension
	// so identifiers like report/1 stay visible.
	localPath = regexp.MustCompile(`(?m)(^|[\s(\[=:\x60"'*>])(?:(?:[A-Za-z]:\\|\\\\|~/|/|\.\.?[/\\]|\.[\pL\pN_-]+[/\\])[^\s<>()\[\]{}\x60"']+|(?:[\pL\pN_.-]+[/\\])+[\pL\pN_.-]+\.[\pL\pN_.-]+)`)
	// Core issues role credentials as newID("cap") + newID("key").
	roleCredential = regexp.MustCompile(`(?i)cap_[0-9a-f]{32}key_[0-9a-f]{32}`)
)

func safeMarkdown(value string) string {
	value = privateKey.ReplaceAllString(value, "[已隐藏凭据]")
	value = embeddedComment.ReplaceAllString(value, "")
	value = logBlock.ReplaceAllString(value, "[已隐藏运行日志]\n")
	value = logLine.ReplaceAllString(value, "[已隐藏运行日志]")
	value = redactJSONLogs(value)
	value = jsonCookie.ReplaceAllString(value, "${1}\"[已隐藏凭据]\"")
	value = cookieHeader.ReplaceAllString(value, "${1}[已隐藏凭据]")
	value = urlCredential.ReplaceAllString(value, "[已隐藏凭据]")
	value = privateURI.ReplaceAllString(value, "[已隐藏链接]")
	value = plainMention.ReplaceAllString(value, "$1＠$2")
	// Handle URLs separately so the local path filter does not touch their paths.
	var result strings.Builder
	last := 0
	for _, loc := range httpURL.FindAllStringIndex(value, -1) {
		result.WriteString(safePlain(value[last:loc[0]]))
		raw := value[loc[0]:loc[1]]
		if safeURL(raw) {
			result.WriteString(raw)
		} else {
			result.WriteString("[已隐藏链接]")
		}
		last = loc[1]
	}
	result.WriteString(safePlain(value[last:]))
	return result.String()
}

func safePlain(value string) string {
	value = roleCredential.ReplaceAllString(value, "[已隐藏凭据]")
	value = credential.ReplaceAllString(value, "[已隐藏凭据]")
	return localPath.ReplaceAllString(value, "${1}[已隐藏本机路径]")
}

// Parse JSON records before filtering individual strings. A log record can
// carry arbitrary private attributes in addition to its message.
func redactJSONLogs(value string) string {
	var result strings.Builder
	last, scanned := 0, 0
	for _, match := range jsonLogStart.FindAllStringSubmatchIndex(value, -1) {
		start := match[2]
		if start < scanned {
			continue
		}
		decoder := json.NewDecoder(strings.NewReader(value[start:]))
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			continue
		}
		scanned = start + int(decoder.InputOffset())
		if !isJSONLog(raw) {
			continue
		}
		result.WriteString(value[last:start])
		result.WriteString("[已隐藏运行日志]")
		last = scanned
	}
	if last == 0 {
		return value
	}
	result.WriteString(value[last:])
	return result.String()
}

func isJSONLog(raw json.RawMessage) bool {
	var records []map[string]json.RawMessage
	if raw[0] == '[' {
		if json.Unmarshal(raw, &records) != nil || len(records) == 0 {
			return false
		}
	} else {
		var record map[string]json.RawMessage
		if json.Unmarshal(raw, &record) != nil {
			return false
		}
		records = append(records, record)
	}
	for _, record := range records {
		var level, message bool
		for key, val := range record {
			switch strings.ToLower(key) {
			case "level", "levelname", "severity":
				level = level || jsonLogLevel.Match(val)
			case "msg", "message":
				message = message || len(val) > 0 && val[0] == '"'
			}
		}
		if !level || !message {
			return false
		}
	}
	return true
}

func safeURL(raw string) bool {
	if strings.ContainsAny(raw, " \t\r\n\\<>`") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil ||
		u.Hostname() == "" || u.Opaque != "" || credential.MatchString(raw) || roleCredential.MatchString(raw) {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast()) {
		return false
	}
	decoded, err := url.QueryUnescape(raw)
	if err != nil || credential.MatchString(decoded) || roleCredential.MatchString(decoded) {
		return false
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return false
	}
	for name := range query {
		switch strings.ToLower(name) {
		case "key", "sig", "signature", "x-amz-signature", "x-goog-signature", "cookie", "set-cookie":
			return false
		}
	}
	return true
}
