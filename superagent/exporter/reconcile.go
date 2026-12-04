package exporter

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/zoumo/mass/superagent/exporter/mirror"
)

type reconcileCore interface {
	Topic(context.Context, string) (mirror.Topic, error)
	Issue(context.Context, string) (mirror.Issue, error)
	Children(context.Context, string, string, int) (changePage[Issue], error)
	binding(context.Context, CandidateKey) (multicaBinding, error)
	saveBinding(context.Context, CandidateKey, multicaBinding) error
}

type reconcileMirror interface {
	Find(context.Context, string) (*mirror.RemoteCard, error)
	Get(context.Context, string) (*mirror.RemoteCard, error)
	Create(context.Context, mirror.Card) (*mirror.RemoteCard, error)
	Update(context.Context, string, mirror.Card) (*mirror.RemoteCard, error)
	SilentNotesAvailable() bool
	FindReport(context.Context, string, string) (string, error)
	AddReport(context.Context, string, mirror.Report) (string, error)
}

type reconciler struct {
	queue    *CandidateQueue
	core     reconcileCore
	remote   reconcileMirror
	render   mirror.Renderer
	pageSize int
	from     time.Time
}

type reconcileFailure struct {
	stage string
	err   error
}

func (e *reconcileFailure) Error() string { return e.stage + ": " + failureCategory(e.err) }
func (e *reconcileFailure) Unwrap() error { return e.err }

func atStage(stage string, err error) error {
	if err == nil {
		return nil
	}
	return &reconcileFailure{stage: stage, err: err}
}

var (
	errParentPending = errors.New("parent reconciliation pending")
	errUnknownWrite  = errors.New("remote write is not confirmed")
	errSourceRecord  = errors.New("invalid or older Core record")
	errReportHistory = errors.New("invalid Core Report history or progress")
)

func failureCategory(err error) string {
	var status coreStatusError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.As(err, &status):
		switch status {
		case http.StatusUnauthorized, http.StatusForbidden:
			return "core_permission"
		case http.StatusNotFound:
			return "core_not_found"
		default:
			return "core_http"
		}
	case errors.Is(err, errCoreRequest):
		return "core_connection"
	case errors.Is(err, errCoreReceipt), errors.Is(err, errSourceRecord):
		return "core_record"
	case errors.Is(err, errBinding):
		return "core_binding"
	case errors.Is(err, errReportHistory):
		return "report_history"
	case errors.Is(err, errParentPending):
		return "parent_pending"
	case errors.Is(err, errUnknownWrite):
		return "unconfirmed_write"
	case errors.Is(err, mirror.ErrAmbiguous):
		return "multica_ambiguous"
	case errors.Is(err, mirror.ErrCommand):
		return "multica_command"
	case errors.Is(err, mirror.ErrTarget):
		return "multica_target"
	case errors.Is(err, mirror.ErrReceipt):
		return "multica_receipt"
	case errors.Is(err, mirror.ErrSilentNotesUnavailable):
		return "silent_notes_unverified"
	default:
		return "local_or_invalid_data"
	}
}

type roundResult struct {
	Completed int
	Failed    int
	Pending   int
	NextRetry time.Time
}

func (r *reconciler) drain(ctx context.Context, cutoff time.Time) (roundResult, error) {
	var result roundResult
	for {
		claim, err := r.queue.ClaimDue(ctx, cutoff)
		if err != nil {
			return result, atStage("claim", err)
		}
		if claim == nil {
			err := r.pending(ctx, &result)
			return result, err
		}

		version, err := r.reconcile(ctx, claim, cutoff)
		if err == nil {
			var removed bool
			removed, err = r.queue.Complete(ctx, *claim, version)
			if removed {
				result.Completed++
			}
			err = atStage("complete", err)
		}
		if err == nil {
			continue
		}

		stage := "reconcile"
		if failure, ok := errors.AsType[*reconcileFailure](err); ok {
			stage = failure.stage
		}
		category := failureCategory(err)
		// Record the retry even if a shutdown signal interrupted a mutation.
		persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		next, retryErr := r.queue.Retry(persist, *claim, time.Now(), stage, category)
		cancel()
		if retryErr != nil {
			return result, atStage("retry", retryErr)
		}
		result.Failed++
		slog.Warn("candidate deferred", "kind", claim.Kind, "source_id", claim.ID, "stage", stage,
			"category", category, "retry_at", next)
	}
}

func (r *reconciler) pending(ctx context.Context, result *roundResult) error {
	var earliest int64
	err := r.queue.db.QueryRowContext(ctx, "SELECT COUNT(*), COALESCE(MIN(ready_at), 0) FROM candidate").
		Scan(&result.Pending, &earliest)
	if earliest != 0 {
		result.NextRetry = time.Unix(0, earliest)
	}
	return atStage("pending", err)
}

func (r *reconciler) reconcile(ctx context.Context, claim *CandidateClaim, cutoff time.Time) (time.Time, error) {
	if claim.Kind == TopicCandidate {
		return r.reconcileTopic(ctx, claim, cutoff)
	}
	return r.reconcileIssue(ctx, claim, cutoff)
}

func (r *reconciler) reconcileTopic(ctx context.Context, claim *CandidateClaim, cutoff time.Time) (time.Time, error) {
	topic, err := r.core.Topic(ctx, claim.ID)
	if err != nil {
		return time.Time{}, atStage("detail", err)
	}
	version, err := claimedVersion(claim, topic.Resource)
	if err != nil {
		return time.Time{}, atStage("detail", err)
	}
	if !r.from.IsZero() {
		created, err := time.Parse(time.RFC3339Nano, topic.CreatedAt)
		if err != nil {
			return time.Time{}, atStage("detail", errSourceRecord)
		}
		if created.Before(r.from) && claim.Intent == (WriteIntent{}) {
			return version, nil
		}
		if created.Before(r.from) {
			return time.Time{}, atStage("scope", errSourceRecord)
		}
	}
	card, err := r.render.Topic(topic)
	if err != nil {
		return time.Time{}, atStage("render", err)
	}
	binding, err := r.core.binding(ctx, claim.CandidateKey)
	if err != nil {
		return time.Time{}, atStage("read_meta", err)
	}
	_, err = r.reconcileCard(ctx, claim, card, binding, cutoff)
	return version, err
}

func (r *reconciler) reconcileIssue(ctx context.Context, claim *CandidateClaim, cutoff time.Time) (time.Time, error) {
	issue, err := r.core.Issue(ctx, claim.ID)
	if err != nil {
		return time.Time{}, atStage("detail", err)
	}
	version, err := claimedVersion(claim, issue.Resource)
	if err != nil || issue.TopicID == "" {
		return time.Time{}, atStage("detail", errSourceRecord)
	}
	parentID, err := r.parent(ctx, issue.TopicID, cutoff)
	if err != nil {
		return time.Time{}, atStage("parent", err)
	}
	card, err := r.render.Issue(issue, parentID)
	if err != nil {
		return time.Time{}, atStage("render", err)
	}
	binding, err := r.core.binding(ctx, claim.CandidateKey)
	if err != nil {
		return time.Time{}, atStage("read_meta", err)
	}
	binding, err = r.reconcileCard(ctx, claim, card, binding, cutoff)
	if err != nil {
		return time.Time{}, err
	}
	return version, r.publishReports(ctx, claim, binding, issue.Reports)
}

func claimedVersion(claim *CandidateClaim, resource mirror.Resource) (time.Time, error) {
	version, err := time.Parse(time.RFC3339Nano, resource.UpdatedAt)
	if err != nil || resource.ID != claim.ID || version.Before(claim.Version) {
		return time.Time{}, errSourceRecord
	}
	return version, nil
}

func (r *reconciler) parent(ctx context.Context, sourceID string, cutoff time.Time) (string, error) {
	key := CandidateKey{Kind: TopicCandidate, ID: sourceID}
	var pending bool
	if err := r.queue.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM candidate WHERE kind = ? AND source_id = ?)",
		key.Kind, key.ID).Scan(&pending); err != nil {
		return "", err
	}
	if pending {
		return "", errParentPending
	}
	binding, err := r.core.binding(ctx, key)
	if err != nil {
		return "", err
	}
	if binding.IssueID != "" {
		_, err = r.remote.Get(ctx, binding.IssueID)
		if !errors.Is(err, mirror.ErrCardMissing) {
			return binding.IssueID, err
		}
	}
	if err := r.queue.enqueue(ctx, Candidate{CandidateKey: key}, cutoff); err != nil {
		return "", err
	}
	return "", errParentPending
}

func (r *reconciler) reconcileCard(ctx context.Context, claim *CandidateClaim, card mirror.Card, binding multicaBinding, cutoff time.Time) (multicaBinding, error) {
	if binding.IssueID != "" {
		// Verify the project before any mutation. The workspace-scoped CLI can
		// otherwise update a card in a different project using its UUID.
		_, err := r.remote.Get(ctx, binding.IssueID)
		if err == nil {
			_, err = r.remote.Update(ctx, binding.IssueID, card)
		}
		if err == nil {
			if claim.Intent.Kind == CardWrite {
				err = r.queue.SetIntent(ctx, claim, WriteIntent{})
			}
			return binding, atStage("settle_card", err)
		}
		if !errors.Is(err, mirror.ErrCardMissing) {
			return binding, atStage("update_card", err)
		}
		// A missing child makes an unresolved note on its old card obsolete.
		if claim.Intent.Kind == ReportWrite {
			if err := r.queue.SetIntent(ctx, claim, WriteIntent{}); err != nil {
				return binding, atStage("settle_report", err)
			}
		}
	} else if claim.Intent.Kind == ReportWrite {
		return binding, atStage("read_meta", errBinding)
	}

	remote, adopted, err := r.findOrCreate(ctx, claim, card, binding.IssueID)
	if err != nil {
		return binding, err
	}
	if claim.Kind == TopicCandidate && binding.IssueID != "" {
		// Durably enqueue children before publishing the new parent identity.
		// A retry can repeat the enqueue. A crash after the meta write cannot
		// lose any of the reparenting work.
		if err := r.enqueueChildren(ctx, claim.ID, cutoff); err != nil {
			return binding, atStage("queue_children", err)
		}
	}
	binding = multicaBinding{IssueID: remote.ID}
	if err := r.core.saveBinding(ctx, claim.CandidateKey, binding); err != nil {
		return binding, atStage("write_meta", err)
	}
	if err := r.queue.SetIntent(ctx, claim, WriteIntent{}); err != nil {
		return binding, atStage("settle_card", err)
	}
	if adopted {
		// An adopted or recovered card can hold an earlier source version.
		_, err := r.remote.Update(ctx, binding.IssueID, card)
		return binding, atStage("update_card", err)
	}
	return binding, nil
}

func (r *reconciler) findOrCreate(ctx context.Context, claim *CandidateClaim, card mirror.Card, missingID string) (*mirror.RemoteCard, bool, error) {
	if claim.Intent.Phase != IntentPrepared {
		found, err := r.remote.Find(ctx, card.Key)
		if err != nil {
			return nil, false, atStage("find_card", err)
		}
		if found != nil {
			if found.ID == missingID {
				return nil, false, atStage("find_card", mirror.ErrAmbiguous)
			}
			if claim.Intent.Phase == IntentResultUnknown {
				intent := claim.Intent
				intent.Phase = IntentAcknowledged
				if err := r.queue.SetIntent(ctx, claim, intent); err != nil {
					return nil, false, atStage("ack_card", err)
				}
			}
			return found, true, nil
		}
		if claim.Intent.Kind != "" {
			return nil, false, atStage("find_card", errUnknownWrite)
		}
		if err := r.queue.SetIntent(ctx, claim, WriteIntent{Kind: CardWrite, Phase: IntentPrepared}); err != nil {
			return nil, false, atStage("prepare_card", err)
		}
	}

	intent := WriteIntent{Kind: CardWrite, Phase: IntentResultUnknown}
	if err := r.queue.SetIntent(ctx, claim, intent); err != nil {
		return nil, false, atStage("prepare_card", err)
	}
	remote, err := r.remote.Create(ctx, card)
	if err != nil {
		return nil, false, atStage("create_card", err)
	}
	intent.Phase = IntentAcknowledged
	return remote, false, atStage("ack_card", r.queue.SetIntent(ctx, claim, intent))
}

func (r *reconciler) enqueueChildren(ctx context.Context, topicID string, cutoff time.Time) error {
	seen := make(map[string]bool)
	for cursor := ""; ; {
		page, err := r.core.Children(ctx, topicID, cursor, r.pageSize)
		if err != nil {
			return err
		}
		candidates := make([]Candidate, 0, len(page.Items))
		for _, issue := range page.Items {
			version, err := time.Parse(time.RFC3339Nano, issue.UpdatedAt)
			if err != nil || issue.ID == "" || issue.TopicID != topicID {
				return errSourceRecord
			}
			candidates = append(candidates, Candidate{Kind: IssueCandidate, ID: issue.ID, Version: version})
		}
		if err := r.queue.requeue(ctx, candidates, cutoff); err != nil {
			return err
		}
		cursor = page.NextCursor
		if cursor == "" {
			return nil
		}
		if seen[cursor] {
			return errCoreReceipt
		}
		seen[cursor] = true
	}
}

func (r *reconciler) publishReports(ctx context.Context, claim *CandidateClaim, binding multicaBinding, reports []mirror.Report) error {
	var next int
	if binding.LastPublishedReportID != "" {
		position := slices.IndexFunc(reports, func(report mirror.Report) bool { return report.ID == binding.LastPublishedReportID })
		if position < 0 {
			return atStage("read_reports", errReportHistory)
		}
		next = position + 1
	}
	if intent := claim.Intent; intent.Kind == ReportWrite {
		switch {
		case next > 0 && reports[next-1].ID == intent.ReportID && intent.Phase != IntentPrepared:
			// The Core write committed before the previous process settled
			// the local intent.
			if err := r.queue.SetIntent(ctx, claim, WriteIntent{}); err != nil {
				return atStage("settle_report", err)
			}
		case next >= len(reports) || reports[next].ID != intent.ReportID:
			return atStage("read_reports", errReportHistory)
		}
	}
	seen := make(map[string]bool, len(reports))
	for _, report := range reports {
		if report.ID == "" || seen[report.ID] {
			return atStage("read_reports", errReportHistory)
		}
		seen[report.ID] = true
	}
	for _, report := range reports[next:] {
		if err := r.confirmReport(ctx, claim, binding.IssueID, report); err != nil {
			return err
		}
		binding.LastPublishedReportID = report.ID
		if err := r.core.saveBinding(ctx, claim.CandidateKey, binding); err != nil {
			return atStage("write_report_meta", err)
		}
		if err := r.queue.SetIntent(ctx, claim, WriteIntent{}); err != nil {
			return atStage("settle_report", err)
		}
	}
	return nil
}

func (r *reconciler) confirmReport(ctx context.Context, claim *CandidateClaim, cardID string, report mirror.Report) error {
	intent := claim.Intent
	if intent.Phase == IntentAcknowledged || intent.Phase == IntentResultUnknown {
		found, err := r.remote.FindReport(ctx, cardID, report.ID)
		if err != nil {
			return atStage("find_report", err)
		}
		if found == "" {
			return atStage("find_report", errUnknownWrite)
		}
		intent.Phase = IntentAcknowledged
		return atStage("ack_report", r.queue.SetIntent(ctx, claim, intent))
	}
	if !r.remote.SilentNotesAvailable() {
		return atStage("prepare_report", mirror.ErrSilentNotesUnavailable)
	}
	if intent.Kind == "" {
		intent = WriteIntent{Kind: ReportWrite, Phase: IntentPrepared, ReportID: report.ID}
		if err := r.queue.SetIntent(ctx, claim, intent); err != nil {
			return atStage("prepare_report", err)
		}
	}
	intent.Phase = IntentResultUnknown
	if err := r.queue.SetIntent(ctx, claim, intent); err != nil {
		return atStage("prepare_report", err)
	}
	if _, err := r.remote.AddReport(ctx, cardID, report); err != nil {
		return atStage("publish_report", err)
	}
	intent.Phase = IntentAcknowledged
	return atStage("ack_report", r.queue.SetIntent(ctx, claim, intent))
}

func (r roundResult) incomplete() error {
	if r.Pending == 0 {
		return nil
	}
	return fmt.Errorf("round incomplete with %d pending candidates", r.Pending)
}
