package exporter

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type Exporter struct {
	config Config
	core   CoreReader
	mirror Mirror
	state  *StateStore
}

type CoreReader interface {
	ListTopics(context.Context, string, string, int) (changePage[Topic], error)
	Topic(context.Context, string) (Topic, error)
	ListIssues(context.Context, string, string, string, int) (changePage[Issue], error)
	IssueSync(context.Context, string, bool) (Issue, error)
}

func New(config Config, state *StateStore, core CoreReader, mirror Mirror) *Exporter {
	return &Exporter{config: config, core: core, mirror: mirror, state: state}
}

func (e *Exporter) RunOnce(ctx context.Context) error {
	target, err := e.mirror.Prepare(ctx)
	if err != nil {
		return err
	}
	if err := e.state.bindTarget(target); err != nil {
		return err
	}
	if err := e.recoverPending(ctx); err != nil {
		return err
	}
	if err := e.syncIssues(ctx); err != nil {
		return err
	}
	return e.syncTopics(ctx)
}

func (e *Exporter) recoverPending(ctx context.Context) error {
	pending := e.state.Pending
	if pending == nil {
		return nil
	}
	issue, err := e.mirror.Find(ctx, pending.Key, true)
	if err != nil {
		return err
	}
	if issue == nil {
		return fmt.Errorf("pending Multica write for %s at phase %s has no confirmed result", pending.Key, pending.Phase)
	}
	kind, id, err := sourceKindFromKey(e.config.CoreID, pending.Key)
	if err != nil || pending.Kind != kind {
		return errors.New("invalid pending source key in state file")
	}
	switch kind {
	case "topic":
		request, err := e.topicMirrorRequest(ctx, id)
		if err != nil {
			return err
		}
		if request == nil || request.Key != pending.Key {
			return fmt.Errorf("pending Topic %s is outside the current sync scope", id)
		}
		if _, err := e.syncExisting(ctx, issue, *request); err != nil {
			return err
		}
	case "issue":
		request, parentRequest, err := e.issueMirrorRequest(ctx, id)
		if err != nil {
			return err
		}
		if request == nil || request.Key != pending.Key {
			return fmt.Errorf("pending Issue %s is outside the current sync scope", id)
		}
		parent, err := e.mirror.Find(ctx, parentRequest.Key, false)
		if err != nil {
			return err
		}
		if parent == nil {
			return fmt.Errorf("pending Issue %s has no confirmed parent Topic card", id)
		}
		if _, err := e.syncExisting(ctx, parent, *parentRequest); err != nil {
			return err
		}
		request.ParentID = parent.ID
		if _, err := e.syncExisting(ctx, issue, *request); err != nil {
			return err
		}
	}
	return e.savePending(nil)
}

func (e *Exporter) syncTopics(ctx context.Context) error {
	for {
		page, err := e.core.ListTopics(ctx, e.state.TopicSince, e.state.TopicCursor, e.config.PageSize)
		if err != nil {
			return err
		}
		if page.UpdatedThrough == "" && len(page.Items) != 0 {
			return errors.New("change page from Core has items without a high-water timestamp")
		}
		if err := validatePageBounds(e.state.TopicSince, e.state.TopicUpper, e.state.TopicCursor, page.UpdatedThrough, page.NextCursor); err != nil {
			return err
		}
		for _, item := range page.Items {
			if err := e.syncTopic(ctx, item.ID); err != nil {
				return err
			}
		}
		next := e.state.State
		next.TopicCursor = page.NextCursor
		next.TopicUpper = page.UpdatedThrough
		if next.TopicCursor == "" {
			if next.TopicUpper != "" {
				next.TopicSince = next.TopicUpper
			}
			next.TopicUpper = ""
		}
		if next != e.state.State {
			if err := e.state.save(next); err != nil {
				return err
			}
		}
		if page.NextCursor == "" {
			return nil
		}
	}
}

func (e *Exporter) syncIssues(ctx context.Context) error {
	for {
		page, err := e.core.ListIssues(ctx, e.state.IssueSince, e.state.TopicCreatedAtFrom, e.state.IssueCursor, e.config.PageSize)
		if err != nil {
			return err
		}
		if page.UpdatedThrough == "" && len(page.Items) != 0 {
			return errors.New("change page from Core has items without a high-water timestamp")
		}
		if err := validatePageBoundsFor("Issue", e.state.IssueSince, e.state.IssueUpper, e.state.IssueCursor, page.UpdatedThrough, page.NextCursor); err != nil {
			return err
		}
		for _, item := range page.Items {
			if err := e.syncIssue(ctx, item.ID); err != nil {
				return err
			}
		}
		next := e.state.State
		next.IssueCursor = page.NextCursor
		next.IssueUpper = page.UpdatedThrough
		if next.IssueCursor == "" {
			if next.IssueUpper != "" {
				next.IssueSince = next.IssueUpper
			}
			next.IssueUpper = ""
		}
		if next != e.state.State {
			if err := e.state.save(next); err != nil {
				return err
			}
		}
		if page.NextCursor == "" {
			return nil
		}
	}
}

func validatePageBounds(since, savedUpper, cursor, upper, nextCursor string) error {
	return validatePageBoundsFor("Topic", since, savedUpper, cursor, upper, nextCursor)
}

func validatePageBoundsFor(resource, since, savedUpper, cursor, upper, nextCursor string) error {
	switch {
	case cursor != "" && cursor == nextCursor:
		return errors.New("repeated change cursor from Core")
	case savedUpper != "" && savedUpper != upper:
		return errors.New("high-water timestamp from Core changed while paging")
	case upper == "" && nextCursor != "":
		return errors.New("change page from Core has a cursor without a high-water timestamp")
	case upper == "" && since == initialSince:
		return nil
	case upper == "":
		return errors.New("change data from Core is older than the saved checkpoint")
	}
	bound, boundErr := time.Parse(time.RFC3339Nano, upper)
	checkpoint, checkpointErr := time.Parse(time.RFC3339Nano, since)
	switch {
	case boundErr != nil || checkpointErr != nil:
		return fmt.Errorf("invalid Core change timestamp for %s", resource)
	case bound.Before(checkpoint):
		return fmt.Errorf("change data from Core is older than the saved checkpoint for %s", resource)
	}
	return nil
}

func (e *Exporter) syncTopic(ctx context.Context, id string) error {
	request, err := e.topicMirrorRequest(ctx, id)
	if err != nil || request == nil {
		return err
	}
	_, err = e.syncMirrorIssue(ctx, *request)
	return err
}

func (e *Exporter) syncIssue(ctx context.Context, id string) error {
	request, parentRequest, err := e.issueMirrorRequest(ctx, id)
	if err != nil || request == nil {
		return err
	}
	parent, err := e.syncMirrorIssue(ctx, *parentRequest)
	if err != nil {
		return err
	}
	request.ParentID = parent.ID
	_, err = e.syncMirrorIssue(ctx, *request)
	return err
}

func (e *Exporter) topicMirrorRequest(ctx context.Context, id string) (*CreateIssue, error) {
	topic, err := e.core.Topic(ctx, id)
	if err != nil {
		return nil, err
	}
	if topic.ID == "" || topic.ID != id {
		return nil, fmt.Errorf("unexpected Topic returned by Core for %s", id)
	}
	createdAt, createdErr := time.Parse(time.RFC3339Nano, topic.CreatedAt)
	_, updatedErr := time.Parse(time.RFC3339Nano, topic.UpdatedAt)
	if createdErr != nil || updatedErr != nil {
		return nil, fmt.Errorf("invalid timestamps from Core for Topic %s", id)
	}
	if !e.topicInScope(createdAt) {
		return nil, nil
	}
	status, err := topicStatus(topic.Status)
	if err != nil {
		return nil, fmt.Errorf("Topic %s: %w", topic.ID, err)
	}
	return &CreateIssue{
		Key: e.sourceKey("topic", topic.ID), Kind: "topic", SourceID: topic.ID, UpdatedAt: topic.UpdatedAt,
		Title: topic.Title, Description: e.topicDescription(topic), Status: status,
	}, nil
}

func (e *Exporter) issueMirrorRequest(ctx context.Context, id string) (*CreateIssue, *CreateIssue, error) {
	issue, err := e.core.IssueSync(ctx, id, e.config.IncludeSummaries)
	if err != nil {
		return nil, nil, err
	}
	if issue.ID == "" || issue.ID != id || issue.TopicID == "" {
		return nil, nil, fmt.Errorf("unexpected Issue returned by Core for %s", id)
	}
	_, createdErr := time.Parse(time.RFC3339Nano, issue.CreatedAt)
	_, updatedErr := time.Parse(time.RFC3339Nano, issue.UpdatedAt)
	if createdErr != nil || updatedErr != nil {
		return nil, nil, fmt.Errorf("invalid timestamps from Core for Issue %s", id)
	}
	if issue.LatestReport != nil {
		if _, err := time.Parse(time.RFC3339Nano, issue.LatestReport.CreatedAt); err != nil {
			return nil, nil, fmt.Errorf("invalid latest Report timestamp from Core for Issue %s", id)
		}
	}
	parentRequest, err := e.topicMirrorRequest(ctx, issue.TopicID)
	if err != nil {
		return nil, nil, err
	}
	if parentRequest == nil {
		return nil, nil, nil
	}
	status, err := issueStatus(issue.Status)
	if err != nil {
		return nil, nil, fmt.Errorf("Issue %s: %w", issue.ID, err)
	}
	return &CreateIssue{
		Key: e.sourceKey("issue", issue.ID), Kind: "issue", SourceID: issue.ID, UpdatedAt: issue.UpdatedAt,
		Title: issue.Title, Description: e.issueDescription(issue), Status: status,
	}, parentRequest, nil
}

func (e *Exporter) syncMirrorIssue(ctx context.Context, request CreateIssue) (*MirrorIssue, error) {
	existing, err := e.mirror.Find(ctx, request.Key, false)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return e.create(ctx, request)
	}
	return e.syncExisting(ctx, existing, request)
}

func (e *Exporter) syncExisting(ctx context.Context, existing *MirrorIssue, request CreateIssue) (*MirrorIssue, error) {
	if !matchesIssue(existing, request) {
		_, err := e.mirror.Update(ctx, existing.ID, UpdateIssue{
			Title: request.Title, Description: request.Description, Status: request.Status, ParentID: request.ParentID,
		})
		if err != nil {
			return nil, err
		}
		return e.confirmWrite(ctx, existing.ID, request)
	}
	return e.confirmIssue(ctx, existing, request)
}

func (e *Exporter) create(ctx context.Context, request CreateIssue) (*MirrorIssue, error) {
	pending := PendingWrite{Key: request.Key, Kind: request.Kind, Phase: pendingPhaseCreate}
	if err := e.savePending(&pending); err != nil {
		return nil, err
	}
	created, err := e.mirror.Create(ctx, request)
	if err != nil {
		return nil, err
	}
	received := pending
	received.Phase = pendingPhaseMetadata
	if err := e.savePending(&received); err != nil {
		return nil, err
	}
	confirmed, err := e.confirmWrite(ctx, created.ID, request)
	if err != nil {
		return nil, err
	}
	return confirmed, e.savePending(nil)
}

func (e *Exporter) savePending(pending *PendingWrite) error {
	next := e.state.State
	next.Pending = pending
	return e.state.save(next)
}

func (e *Exporter) confirmWrite(ctx context.Context, id string, request CreateIssue) (*MirrorIssue, error) {
	issue, err := e.mirror.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if !matchesIssue(issue, request) {
		return nil, fmt.Errorf("readback differs for Multica issue %s and source %s", id, request.Key)
	}
	return e.confirmIssue(ctx, issue, request)
}

func (e *Exporter) confirmIssue(ctx context.Context, issue *MirrorIssue, request CreateIssue) (*MirrorIssue, error) {
	expected := e.sourceMetadata(request.Key, request.Kind, request.SourceID, request.UpdatedAt)
	confirmed, err := e.ensureMetadata(ctx, issue, expected)
	if err != nil {
		return nil, err
	}
	if !matchesIssue(confirmed, request) {
		return nil, fmt.Errorf("readback differs for Multica issue %s and source %s", issue.ID, request.Key)
	}
	return confirmed, nil
}

func matchesIssue(issue *MirrorIssue, request CreateIssue) bool {
	return issue.Title == request.Title && issue.Description == request.Description &&
		issue.Status == request.Status && issue.ParentID == request.ParentID
}

type metadataValue struct {
	key   string
	value string
}

func (e *Exporter) sourceMetadata(key, kind, sourceID, updatedAt string) []metadataValue {
	return []metadataValue{
		{coreMetadata, e.config.CoreID},
		{sourceIDMetadata, sourceID},
		{sourceKindMetadata, kind},
		{sourceTimeMetadata, updatedAt},
		{sourceKeyMetadata, key},
	}
}

func (e *Exporter) ensureMetadata(ctx context.Context, issue *MirrorIssue, expected []metadataValue) (*MirrorIssue, error) {
	changed := false
	for _, entry := range expected {
		if issue.Metadata[entry.key] != entry.value {
			if err := e.mirror.SetMetadata(ctx, issue.ID, entry.key, entry.value); err != nil {
				return nil, fmt.Errorf("set metadata key %s for Multica issue %s: %w", entry.key, issue.ID, err)
			}
			changed = true
		}
	}
	if !changed {
		return issue, nil
	}
	confirmed, err := e.mirror.Get(ctx, issue.ID)
	if err != nil {
		return nil, err
	}
	for _, entry := range expected {
		if confirmed.Metadata[entry.key] != entry.value {
			return nil, fmt.Errorf("readback differs for metadata key %s on Multica issue %s", entry.key, issue.ID)
		}
	}
	return confirmed, nil
}

func (e *Exporter) sourceKey(kind, id string) string {
	return url.PathEscape(e.config.CoreID) + "/" + kind + "/" + url.PathEscape(id)
}

func (e *Exporter) topicInScope(createdAt time.Time) bool {
	if e.state.TopicCreatedAtFrom == "" {
		return true
	}
	from, _ := time.Parse(time.RFC3339Nano, e.state.TopicCreatedAtFrom)
	return !createdAt.Before(from)
}

func (e *Exporter) topicDescription(topic Topic) string {
	var text strings.Builder
	text.WriteString(descriptionMarker(e.sourceKey("topic", topic.ID)))
	text.WriteString("\n\n**Superagent Topic** `")
	text.WriteString(topic.ID)
	text.WriteString("`\n\n")
	writeFact(&text, "Core 状态", topic.Status)
	writeFact(&text, "创建时间", topic.CreatedAt)
	writeFact(&text, "更新时间", topic.UpdatedAt)
	writeFact(&text, "详情", e.config.DetailURL("topic", topic.ID))
	if e.config.IncludeSummaries {
		summary := strings.Join(strings.Fields(topic.Goal), " ")
		if summary == "" {
			summary = strings.Join(strings.Fields(topic.Description), " ")
		}
		if summary != "" {
			writeFact(&text, "目标摘要", markdownSummary(summary, 1000))
		}
	}
	if links := allowedPullRequestURLs(topic.PullRequests); len(links) != 0 {
		text.WriteString("\n**Pull Requests**\n")
		for _, link := range links {
			text.WriteString("- <")
			text.WriteString(link)
			text.WriteString(">\n")
		}
	}
	return strings.TrimSpace(text.String()) + "\n"
}

func (e *Exporter) issueDescription(issue Issue) string {
	var text strings.Builder
	text.WriteString(descriptionMarker(e.sourceKey("issue", issue.ID)))
	text.WriteString("\n\n**Superagent Issue**\n\n")
	writeFact(&text, "源 ID", issue.ID)
	writeFact(&text, "父 Topic ID", issue.TopicID)
	writeFact(&text, "Core 状态", issue.Status)
	writeFact(&text, "创建时间", issue.CreatedAt)
	writeFact(&text, "更新时间", issue.UpdatedAt)
	writeFact(&text, "详情", e.config.DetailURL("issue", issue.ID))
	writeFact(&text, "阻塞数量", strconv.Itoa(issue.BlockerCount))
	if issue.LatestReport == nil {
		writeFact(&text, "最近 Report", "无")
	} else {
		writeFact(&text, "最近 Report 类型", issue.LatestReport.Kind)
		writeFact(&text, "最近 Report 提交时间", issue.LatestReport.CreatedAt)
	}
	if e.config.IncludeSummaries {
		if issue.Goal != "" {
			writeFact(&text, "目标摘要", markdownSummary(issue.Goal, 1000))
		}
		writeBlockerSummaries(&text, issue.Blockers)
		if issue.LatestReport != nil && issue.LatestReport.Summary != "" {
			writeFact(&text, "Report 摘要", markdownSummary(issue.LatestReport.Summary, 1000))
		}
	}
	return strings.TrimSpace(text.String()) + "\n"
}

func writeBlockerSummaries(text *strings.Builder, blockers []IssueBlocker) {
	if len(blockers) == 0 {
		return
	}
	text.WriteString("\n**阻塞摘要**\n")
	for index, blocker := range blockers {
		if index == 5 {
			break
		}
		reason := markdownSummary(blocker.Reason, 500)
		if reason == "" {
			continue
		}
		text.WriteString("- ")
		if blocker.Kind != "" {
			text.WriteString(blocker.Kind)
			text.WriteString(": ")
		}
		text.WriteString(reason)
		if blocker.DependencyIssueID != "" {
			text.WriteString(" (dependency `")
			text.WriteString(blocker.DependencyIssueID)
			text.WriteString("`)")
		}
		text.WriteString("\n")
	}
}

func markdownSummary(value string, limit int) string {
	compact := strings.Join(strings.Fields(value), " ")
	if compact == "" {
		return ""
	}
	escaped := strings.NewReplacer("\\", "\\\\", "[", "\\[", "<", "\\<", "@", "\\@").Replace(truncate(compact, limit))
	return escaped
}

func allowedPullRequestURLs(links []PullRequest) []string {
	seen := make(map[string]bool, len(links))
	allowed := make([]string, 0, len(links))
	for _, link := range links {
		raw := link.CanonicalURL
		if seen[raw] || !validPullRequestURL(raw) {
			continue
		}
		seen[raw] = true
		allowed = append(allowed, raw)
	}
	return allowed
}

func validPullRequestURL(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Hostname() == "" || parsed.Opaque != "" || parsed.User != nil ||
		strings.ContainsAny(raw, " \t\r\n\\<>`") {
		return false
	}
	_, err = url.QueryUnescape(parsed.RawQuery)
	return err == nil
}

func descriptionMarker(key string) string {
	return "<!-- superagent-export:" + key + " -->"
}

func hasDescriptionMarker(description, key string) bool {
	line, _, _ := strings.Cut(description, "\n")
	return line == descriptionMarker(key)
}

func writeFact(text *strings.Builder, name, value string) {
	if value == "" {
		return
	}
	text.WriteString("- ")
	text.WriteString(name)
	text.WriteString(": ")
	text.WriteString(value)
	text.WriteString("\n")
}

func truncate(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit]) + "…"
}

func topicStatus(status string) (string, error) {
	switch status {
	case "active":
		return "in_progress", nil
	case "completed":
		return "done", nil
	case "canceled":
		//nolint:misspell // Multica wire status.
		return "cancelled", nil
	default:
		return "", fmt.Errorf("unsupported Topic status %q", status)
	}
}

func issueStatus(status string) (string, error) {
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
		//nolint:misspell // Multica wire status.
		return "cancelled", nil
	default:
		return "", fmt.Errorf("unsupported Issue status %q", status)
	}
}
