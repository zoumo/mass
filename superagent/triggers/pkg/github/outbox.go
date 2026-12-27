package github

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/zoumo/mass/superagent/core/pkg/triggeridentity"
	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
	"github.com/zoumo/mass/superagent/triggers/internal/trigger"
)

const (
	githubOutboxScanInterval = time.Second
	githubOutboxBudget       = 24 * time.Hour
	githubOutboxMarkerPrefix = "mass-superagent:outbox:"
	githubOutboxUnknownCode  = "github_comment_outcome_unknown"
)

type githubOutboxReceipt struct {
	TaskID    string `json:"taskId,omitempty"`
	ErrorCode string `json:"errorCode,omitempty"`
	RetryAt   string `json:"retryAt,omitempty"`
	Uncertain bool   `json:"uncertain,omitempty"`
}

type githubOutboxState struct {
	Status  string               `json:"status"`
	Receipt *githubOutboxReceipt `json:"receipt,omitempty"`
}

type githubOutboxScanKey struct {
	target   githubReplyTarget
	status   string
	receipt  githubOutboxReceipt
	evidence githubOutboxEvidence
}

type githubOutboxScan struct {
	key      githubOutboxScanKey
	deadline time.Time
	cursor   githubCommentCursor
}

func (s githubOutboxState) receipt() githubOutboxReceipt {
	if s.Receipt == nil {
		return githubOutboxReceipt{}
	}
	return *s.Receipt
}

type githubOutboxItem struct {
	githubOutboxState
	ID          string          `json:"id"`
	Source      string          `json:"source"`
	AccountID   string          `json:"accountId"`
	ReplyTarget json.RawMessage `json:"replyTarget"`
	Content     struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	} `json:"content"`
}

func (item githubOutboxItem) markdown() (string, string) {
	var data struct {
		Text string `json:"text"`
	}
	if item.Content.Type != "markdown" || json.Unmarshal(item.Content.Data, &data) != nil || strings.TrimSpace(data.Text) == "" {
		return "", "github_reply_requires_markdown"
	}
	if strings.Contains(data.Text, githubOutboxMarkerPrefix) {
		return "", "github_reply_reserved_marker"
	}
	return data.Text, ""
}

type githubOutboxResult struct {
	Expected  githubOutboxState `json:"expected"`
	Outcome   string            `json:"outcome"`
	ErrorCode string            `json:"errorCode,omitempty"`
	TaskID    string            `json:"taskId,omitempty"`
}

func parseGitHubOutboxTarget(raw json.RawMessage) (githubReplyTarget, bool) {
	var target githubReplyTarget
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&target) != nil || target.Version != 1 || target.Kind != "discussion_comment" ||
		!triggeridentity.ValidGitHubRepository(target.Repository) || target.Number <= 0 ||
		(target.SubjectType != "issue" && target.SubjectType != "pull_request") {
		return githubReplyTarget{}, false
	}
	id, err := strconv.ParseInt(target.SubjectID, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != target.SubjectID {
		return githubReplyTarget{}, false
	}
	target.Repository = strings.ToLower(target.Repository)
	return target, true
}

func githubOutboxMarker(id string) string {
	return fmt.Sprintf("<!-- %sv1:%x -->", githubOutboxMarkerPrefix, sha256.Sum256([]byte(id)))
}

func (t *githubTrigger) pollOutbox(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return nil
	default:
	}
	if time.Now().Before(t.outboxNext) {
		return nil
	}
	defer func() {
		if t.outboxCursor == "" {
			now := time.Now()
			t.outboxNext = now.Add(githubOutboxScanInterval)
			maps.DeleteFunc(t.outboxScans, func(_ string, scan githubOutboxScan) bool {
				return !now.Before(scan.deadline)
			})
		}
	}()
	path := coreclient.OutboxMessagesPath + "?view=delivery&limit=1&cursor=" + url.QueryEscape(t.outboxCursor)
	raw, code, _ := t.core.Request(ctx, http.MethodGet, path, nil, 8<<20)
	var page struct {
		Items      []githubOutboxItem `json:"items"`
		NextCursor string             `json:"nextCursor"`
	}
	if code != "" || json.Unmarshal(raw, &page) != nil || page.Items == nil {
		if ctx.Err() == nil {
			if code == "" {
				code = "core_response_unknown"
			}
			t.logOutbox("github_outbox_poll_failed", "", code)
		}
		t.outboxCursor = ""
		return nil
	}
	for _, item := range page.Items {
		if ctx.Err() != nil {
			break
		}
		if err := t.deliverOutbox(ctx, item); err != nil {
			return err
		}
	}
	if page.NextCursor == t.outboxCursor {
		page.NextCursor = ""
	}
	t.outboxCursor = page.NextCursor
	return nil
}

func (t *githubTrigger) deliverOutbox(ctx context.Context, item githubOutboxItem) error {
	if item.ID == "" || item.Source != githubSource || item.AccountID != t.config.AccountID ||
		(item.Status != "pending" && item.Status != "failed") {
		return nil
	}
	if err := t.checkDeliveryIdentity(); err != nil {
		return err
	}
	scan := t.outboxScans[item.ID]
	delete(t.outboxScans, item.ID)
	evidence, err := t.store.outboxEvidence(item.ID)
	if err != nil {
		return errors.New("cannot read GitHub Outbox evidence")
	}
	switch evidence.Phase {
	case githubOutboxSent:
		t.settleOutbox(ctx, item, "sent", "")
		return nil
	case githubOutboxUncertain:
		t.settleExpiredOutbox(ctx, item)
		return nil
	case githubOutboxRejected:
		t.settleOutbox(ctx, item, "permanent_failure", evidence.ErrorCode)
		return nil
	}

	target, valid := parseGitHubOutboxTarget(item.ReplyTarget)
	prior := item.receipt()
	if evidence.Phase == githubOutboxUnknown {
		return t.reconcileOutbox(ctx, item, evidence, scan, valid && evidence.Target == target)
	}
	if !valid || evidence.Phase != "" && evidence.Target != target {
		t.settleOutbox(ctx, item, "permanent_failure", "github_invalid_reply_target")
		return nil
	}
	if prior.Uncertain || prior.TaskID != "" {
		evidence = githubOutboxEvidence{Target: target, Phase: githubOutboxUnknown, StartedAt: time.Now()}
		if err := t.store.saveOutboxEvidence(item.ID, evidence); err != nil {
			return err
		}
		return t.reconcileOutbox(ctx, item, evidence, scan, true)
	}
	if repo, _ := t.config.repository(target.Repository); !repo.repliesEnabled() {
		t.settleOutbox(ctx, item, "permanent_failure", "github_reply_disabled")
		return nil
	}
	if evidence.Phase == githubOutboxRetryable && prior.RetryAt == evidence.RetryFrom {
		t.settleOutbox(ctx, item, "retryable_failure", evidence.ErrorCode)
		return nil
	}
	body, code := item.markdown()
	if code != "" {
		t.settleOutbox(ctx, item, "permanent_failure", code)
		return nil
	}
	if time.Now().Before(t.api.pauseUntil) {
		return nil
	}
	page, lookupErr, storeErr := t.lookupOutbox(ctx, item, target, evidence, scan)
	if storeErr != nil || ctx.Err() != nil {
		return storeErr
	}
	intent := githubOutboxEvidence{Target: target, Phase: githubOutboxUnknown, StartedAt: time.Now()}
	switch {
	case githubDefinitiveRejection(lookupErr):
		t.settleOutbox(ctx, item, "permanent_failure", lookupErr.Error())
	case lookupErr != nil:
		t.settleOutbox(ctx, item, "retryable_failure", lookupErr.Error())
	case page.next.page != 0:
		return nil
	case page.comment.ID > 0:
		return t.confirmOutbox(ctx, item, intent, page.comment)
	case time.Now().Before(t.api.pauseUntil):
		t.settleOutbox(ctx, item, "retryable_failure", errGitHubRateLimited.Error())
	default:
		return t.sendOutbox(ctx, item, intent, body)
	}
	return nil
}

func githubDefinitiveRejection(err error) bool {
	if status, ok := errors.AsType[githubHTTPError](err); ok {
		switch status.status {
		case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect,
			http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed,
			http.StatusGone, http.StatusUnprocessableEntity, http.StatusRequestEntityTooLarge:
			return true
		}
	}
	return errors.Is(err, errGitHubReplyTargetChanged) || errors.Is(err, errGitHubCredentialReuse) ||
		errors.Is(err, errGitHubManagementCredentialReuse) || errors.Is(err, errGitHubEgressInvalid)
}

func (t *githubTrigger) lookupOutbox(ctx context.Context, item githubOutboxItem, target githubReplyTarget, evidence githubOutboxEvidence, scan githubOutboxScan) (githubCommentPage, error, error) {
	now := time.Now()
	key := githubOutboxScanKey{target: target, status: item.Status, receipt: item.receipt(), evidence: evidence}
	reconciling := evidence.Phase == githubOutboxUnknown
	if scan.key != key || !now.Before(scan.deadline) {
		deadline := now.Add(githubOutboxBudget)
		if reconciling {
			deadline = evidence.StartedAt.Add(githubOutboxBudget)
		}
		scan = githubOutboxScan{key: key, deadline: deadline, cursor: githubCommentCursor{page: 1}}
	}
	read, cancel := context.WithDeadline(ctx, scan.deadline)
	defer cancel()
	before := t.api.pauseUntil
	err := t.api.verifyOutboxTarget(read, target)
	var page githubCommentPage
	if err == nil {
		page, err = t.api.readOutboxCommentPage(read, target, t.config.AccountID, githubOutboxMarker(item.ID), scan.cursor)
	}
	if err == nil && page.next.page == 0 && page.comment.ID == 0 && !reconciling {
		err = t.api.verifyOutboxTarget(read, target)
	}
	if err == nil && read.Err() != nil {
		err = errors.New("github_outbox_request_failed")
	}
	if err == nil && page.next.page != 0 {
		scan.cursor = page.next
		if t.outboxScans == nil {
			t.outboxScans = make(map[string]githubOutboxScan)
		}
		t.outboxScans[item.ID] = scan
	}
	return page, err, t.persistOutboxRateLimit(before)
}

func (t *githubTrigger) reconcileOutbox(ctx context.Context, item githubOutboxItem, evidence githubOutboxEvidence, scan githubOutboxScan, sameTarget bool) error {
	if !time.Now().Before(evidence.StartedAt.Add(githubOutboxBudget)) {
		evidence.Phase = githubOutboxUncertain
		evidence.ErrorCode = "github_reconciliation_expired"
		if err := t.store.saveOutboxEvidence(item.ID, evidence); err != nil {
			return err
		}
		t.settleExpiredOutbox(ctx, item)
		return nil
	}
	if time.Now().Before(t.api.pauseUntil) {
		if !item.receipt().Uncertain {
			t.settleOutbox(ctx, item, "unknown", githubOutboxUnknownCode)
		}
		return nil
	}
	if _, allowed := t.config.repository(evidence.Target.Repository); sameTarget && allowed {
		page, lookupErr, storeErr := t.lookupOutbox(ctx, item, evidence.Target, evidence, scan)
		if storeErr != nil || ctx.Err() != nil {
			return storeErr
		}
		if lookupErr == nil {
			switch {
			case page.next.page != 0:
				return nil
			case page.comment.ID > 0:
				return t.confirmOutbox(ctx, item, evidence, page.comment)
			}
		}
	}
	t.settleOutbox(ctx, item, "unknown", githubOutboxUnknownCode)
	return nil
}

func (t *githubTrigger) settleExpiredOutbox(ctx context.Context, item githubOutboxItem) {
	if !item.receipt().Uncertain {
		t.settleOutbox(ctx, item, "unknown", githubOutboxUnknownCode)
		return
	}
	t.settleOutbox(ctx, item, "permanent_failure", "github_reconciliation_expired")
}

func (t *githubTrigger) sendOutbox(ctx context.Context, item githubOutboxItem, evidence githubOutboxEvidence, body string) error {
	evidence.StartedAt = time.Now()
	if err := t.store.saveOutboxEvidence(item.ID, evidence); err != nil {
		return err
	}
	before := t.api.pauseUntil
	marker := githubOutboxMarker(item.ID)
	comment, postErr := t.api.postOutboxComment(ctx, evidence.Target, body+"\n\n"+marker)
	if err := t.persistOutboxRateLimit(before); err != nil {
		return err
	}
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	switch {
	case postErr == nil && comment.matches(evidence.Target, t.config.AccountID, marker):
		return t.confirmOutbox(settle, item, evidence, comment)
	case errors.Is(postErr, errGitHubRateLimited), errors.Is(postErr, errGitHubEgressUnavailable):
		evidence.Phase, evidence.ErrorCode = githubOutboxRetryable, postErr.Error()
		evidence.RetryFrom = item.receipt().RetryAt
		if err := t.store.saveOutboxEvidence(item.ID, evidence); err != nil {
			return err
		}
		t.settleOutbox(settle, item, "retryable_failure", evidence.ErrorCode)
	case githubDefinitiveRejection(postErr):
		evidence.Phase, evidence.ErrorCode = githubOutboxRejected, postErr.Error()
		if err := t.store.saveOutboxEvidence(item.ID, evidence); err != nil {
			return err
		}
		t.settleOutbox(settle, item, "permanent_failure", evidence.ErrorCode)
	default:
		t.settleOutbox(settle, item, "unknown", githubOutboxUnknownCode)
	}
	return nil
}

func (t *githubTrigger) persistOutboxRateLimit(previous time.Time) error {
	if t.api.pauseUntil.After(previous) {
		if err := t.store.writeGitHubRateLimit(t.store.ctx, t.store.entities, t.api.pauseUntil); err != nil {
			return errors.New("cannot persist GitHub Outbox rate limit")
		}
	}
	return nil
}

func (t *githubTrigger) confirmOutbox(ctx context.Context, item githubOutboxItem, evidence githubOutboxEvidence, comment githubOutboxComment) error {
	evidence.Phase, evidence.CommentID, evidence.URL = githubOutboxSent, comment.ID, comment.URL
	if err := t.store.saveOutboxEvidence(item.ID, evidence); err != nil {
		return err
	}
	t.settleOutbox(ctx, item, "sent", "")
	return nil
}

func (t *githubTrigger) settleOutbox(ctx context.Context, item githubOutboxItem, outcome, errorCode string) {
	path := coreclient.OutboxMessagesPath + "/" + url.PathEscape(item.ID)
	result := githubOutboxResult{Expected: item.githubOutboxState, Outcome: outcome, ErrorCode: errorCode, TaskID: item.receipt().TaskID}
	raw, code, _ := t.core.Patch(ctx, path, result)
	conflict := code == "conflict"
	if conflict {
		raw, code, _ = t.core.Request(ctx, http.MethodGet, path+"?view=delivery", nil, 8<<20)
	}
	var confirmed githubOutboxItem
	if code == "" && json.Unmarshal(raw, &confirmed) == nil && confirmed.ID == item.ID &&
		(!conflict || confirmed.Source == githubSource && confirmed.AccountID == t.config.AccountID) &&
		result.matches(confirmed.githubOutboxState) {
		t.logOutbox("github_outbox_"+outcome, item.ID, errorCode)
		return
	}
	if code == "" {
		code = "core_receipt_unconfirmed"
	}
	t.logOutbox("github_outbox_receipt_unconfirmed", item.ID, code)
}

func (r githubOutboxResult) matches(state githubOutboxState) bool {
	receipt := state.receipt()
	uncertain := r.Outcome == "unknown" || r.Expected.receipt().Uncertain
	if receipt.ErrorCode != r.ErrorCode || receipt.TaskID != r.TaskID || receipt.Uncertain != uncertain {
		return false
	}
	switch r.Outcome {
	case "sent":
		return state.Status == "sent" && receipt.RetryAt == ""
	case "permanent_failure":
		return state.Status == "failed" && receipt.RetryAt == ""
	default:
		_, err := time.Parse(time.RFC3339Nano, receipt.RetryAt)
		return state.Status == "failed" && err == nil
	}
}

func (t *githubTrigger) logOutbox(event, id, code string) {
	trigger.WriteDiagnostic(t.log, map[string]string{"event": event, "outboxId": id, "error": code})
}
