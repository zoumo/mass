package exporter

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/zoumo/mass/superagent/exporter/pkg/mirror"
)

type reconcileCore interface {
	Issue(context.Context, string) (mirror.Issue, error)
	Ticket(context.Context, string) (mirror.Ticket, error)
	binding(context.Context, CandidateKey) (multicaBinding, error)
	saveBinding(context.Context, CandidateKey, multicaBinding) error
}

type reconcileMirror interface {
	Find(context.Context, string, string) (*mirror.RemoteCard, error)
	Get(context.Context, string) (*mirror.RemoteCard, error)
	Create(context.Context, mirror.Card) (*mirror.RemoteCard, error)
	Update(context.Context, string, mirror.Card) (*mirror.RemoteCard, error)
	SilentNotesAvailable() bool
	FindReply(context.Context, string, string) (string, error)
	AddReply(context.Context, string, mirror.Reply) (string, error)
}

type reconciler struct {
	queue  *CandidateQueue
	core   reconcileCore
	remote reconcileMirror
	render mirror.Renderer
	from   time.Time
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

	errUnknownWrite = errors.New("remote write is not confirmed")
	errSourceRecord = errors.New("invalid or older Core record")
	errReplyHistory = errors.New("invalid Core Reply history or progress")
)

const candidatePersistTimeout = 5 * time.Second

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
	case errors.Is(err, errReplyHistory):
		return "reply_history"
	case errors.Is(err, errParentPending):
		return "parent_pending"
	case errors.Is(err, errUnknownWrite):
		return "unconfirmed_write"
	case errors.Is(err, mirror.ErrCLIRoute):
		return "multica_cli_server_changed_or_unavailable"
	case errors.Is(err, mirror.ErrCLINotStarted):
		return "multica_cli_not_started"
	case errors.Is(err, mirror.ErrCreateProject):
		return "multica_initial_project"
	case errors.Is(err, mirror.ErrAmbiguous):
		return "multica_ambiguous"
	case errors.Is(err, mirror.ErrCardUnavailable):
		return "multica_card_unavailable"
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
		persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), candidatePersistTimeout)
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
	if claim.Kind == IssueCandidate {
		return r.reconcileIssue(ctx, claim)
	}
	return r.reconcileTicket(ctx, claim, cutoff)
}

func (r *reconciler) reconcileIssue(ctx context.Context, claim *CandidateClaim) (time.Time, error) {
	issue, err := r.core.Issue(ctx, claim.ID)
	if err != nil {
		return time.Time{}, atStage("detail", err)
	}
	version, err := claimedVersion(claim, issue.Resource)
	if err != nil {
		return time.Time{}, atStage("detail", err)
	}
	if !r.from.IsZero() {
		created, err := time.Parse(time.RFC3339Nano, issue.CreatedAt)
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
	card, err := r.render.Issue(issue)
	if err != nil {
		return time.Time{}, atStage("render", err)
	}
	binding, err := r.core.binding(ctx, claim.CandidateKey)
	if err != nil {
		return time.Time{}, atStage("read_meta", err)
	}
	_, err = r.reconcileCard(ctx, claim, card, binding)
	return version, err
}

func (r *reconciler) reconcileTicket(ctx context.Context, claim *CandidateClaim, cutoff time.Time) (time.Time, error) {
	ticket, err := r.core.Ticket(ctx, claim.ID)
	if err != nil {
		return time.Time{}, atStage("detail", err)
	}
	version, err := claimedVersion(claim, ticket.Resource)
	if err != nil || ticket.IssueID == "" {
		return time.Time{}, atStage("detail", errSourceRecord)
	}
	parentID, err := r.parent(ctx, ticket.IssueID, cutoff)
	if err != nil {
		return time.Time{}, atStage("parent", err)
	}
	card, err := r.render.Ticket(ticket, parentID)
	if err != nil {
		return time.Time{}, atStage("render", err)
	}
	binding, err := r.core.binding(ctx, claim.CandidateKey)
	if err != nil {
		return time.Time{}, atStage("read_meta", err)
	}
	binding, err = r.reconcileCard(ctx, claim, card, binding)
	if err != nil {
		return time.Time{}, err
	}
	return version, r.publishReplies(ctx, claim, binding, ticket.Replies)
}

func claimedVersion(claim *CandidateClaim, resource mirror.Resource) (time.Time, error) {
	version, err := time.Parse(time.RFC3339Nano, resource.UpdatedAt)
	if err != nil || resource.ID != claim.ID || version.Before(claim.Version) {
		return time.Time{}, errSourceRecord
	}
	return version, nil
}

func (r *reconciler) parent(ctx context.Context, sourceID string, cutoff time.Time) (string, error) {
	key := CandidateKey{Kind: IssueCandidate, ID: sourceID}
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
		return binding.IssueID, r.checkBoundCard(ctx, binding.IssueID, mirror.SourceKey(key.Kind, key.ID))
	}
	if err := r.queue.enqueue(ctx, Candidate{CandidateKey: key}, cutoff); err != nil {
		return "", err
	}
	return "", errParentPending
}

func (r *reconciler) checkBoundCard(ctx context.Context, id, sourceKey string) error {
	card, err := r.remote.Get(ctx, id)
	if err == nil && !mirror.HasSourceMarker(card.Description, sourceKey) {
		return errBinding
	}
	return err
}

func (r *reconciler) reconcileCard(ctx context.Context, claim *CandidateClaim, card mirror.Card, binding multicaBinding) (multicaBinding, error) {
	if binding.IssueID != "" {
		// Keep the binding even on a 404. The CLI cannot prove deletion.
		if err := r.checkBoundCard(ctx, binding.IssueID, card.Key); err != nil {
			return binding, atStage("update_card", err)
		}
		if _, err := r.remote.Update(ctx, binding.IssueID, card); err != nil {
			return binding, atStage("update_card", err)
		}
		if claim.Intent.Kind == CardWrite {
			return binding, atStage("settle_card", r.queue.SetIntent(ctx, claim, WriteIntent{}))
		}
		return binding, nil
	}
	if claim.Intent.Kind == ReplyWrite {
		return binding, atStage("read_meta", errBinding)
	}

	remote, adopted, err := r.findOrCreate(ctx, claim, card)
	if err != nil {
		return binding, err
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

func (r *reconciler) findOrCreate(ctx context.Context, claim *CandidateClaim, card mirror.Card) (*mirror.RemoteCard, bool, error) {
	intent := claim.Intent
	if intent.Phase == IntentResultUnknown || intent.Phase == IntentAcknowledged {
		found, err := r.remote.Find(ctx, card.Key, intent.CreateAttempt)
		if err != nil {
			return nil, false, atStage("find_card", err)
		}
		if found == nil {
			return nil, false, atStage("find_card", errUnknownWrite)
		}
		intent.Phase = IntentAcknowledged
		if err := r.queue.SetIntent(ctx, claim, intent); err != nil {
			return nil, false, atStage("ack_card", err)
		}
		return found, true, nil
	}

	if intent.Kind == "" {
		intent = WriteIntent{Kind: CardWrite, Phase: IntentPrepared, CreateAttempt: rand.Text()}
		if err := r.queue.SetIntent(ctx, claim, intent); err != nil {
			return nil, false, atStage("prepare_card", err)
		}
	}
	intent.Phase = IntentResultUnknown
	if err := r.queue.SetIntent(ctx, claim, intent); err != nil {
		return nil, false, atStage("prepare_card", err)
	}
	remote, err := r.remote.Create(ctx, card.ForCreate(intent.CreateAttempt))
	if err != nil {
		return nil, false, atStage("create_card", r.deferUnsent(ctx, claim, err))
	}
	intent.Phase = IntentAcknowledged
	return remote, false, atStage("ack_card", r.queue.SetIntent(ctx, claim, intent))
}

// Only failures that prove the write command never started allow another
// attempt. Cancellation after launch does not provide that proof.
func (r *reconciler) deferUnsent(ctx context.Context, claim *CandidateClaim, err error) error {
	if !errors.Is(err, mirror.ErrCLIRoute) && !errors.Is(err, mirror.ErrCLINotStarted) && !errors.Is(err, mirror.ErrCreateProject) {
		return err
	}
	// Persist locally even if shutdown interrupted the CLI preflight.
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), candidatePersistTimeout)
	defer cancel()
	intent := claim.Intent
	intent.Phase = IntentPrepared
	return errors.Join(err, r.queue.SetIntent(persist, claim, intent))
}

func (r *reconciler) publishReplies(ctx context.Context, claim *CandidateClaim, binding multicaBinding, replies []mirror.Reply) error {
	var next int
	if binding.LastPublishedReplyID != "" {
		position := slices.IndexFunc(replies, func(reply mirror.Reply) bool { return reply.ID == binding.LastPublishedReplyID })
		if position < 0 {
			return atStage("read_replies", errReplyHistory)
		}
		next = position + 1
	}
	if intent := claim.Intent; intent.Kind == ReplyWrite {
		switch {
		case next > 0 && replies[next-1].ID == intent.ReplyID && intent.Phase != IntentPrepared:
			// The Core write committed before the previous process settled
			// the local intent.
			if err := r.queue.SetIntent(ctx, claim, WriteIntent{}); err != nil {
				return atStage("settle_reply", err)
			}
		case next >= len(replies) || replies[next].ID != intent.ReplyID:
			return atStage("read_replies", errReplyHistory)
		}
	}
	seen := make(map[string]bool, len(replies))
	for _, reply := range replies {
		if reply.ID == "" || seen[reply.ID] {
			return atStage("read_replies", errReplyHistory)
		}
		seen[reply.ID] = true
	}
	for _, reply := range replies[next:] {
		if err := r.confirmReply(ctx, claim, binding.IssueID, reply); err != nil {
			return err
		}
		binding.LastPublishedReplyID = reply.ID
		if err := r.core.saveBinding(ctx, claim.CandidateKey, binding); err != nil {
			return atStage("write_reply_meta", err)
		}
		if err := r.queue.SetIntent(ctx, claim, WriteIntent{}); err != nil {
			return atStage("settle_reply", err)
		}
	}
	return nil
}

func (r *reconciler) confirmReply(ctx context.Context, claim *CandidateClaim, cardID string, reply mirror.Reply) error {
	intent := claim.Intent
	if intent.Phase == IntentAcknowledged || intent.Phase == IntentResultUnknown {
		found, err := r.remote.FindReply(ctx, cardID, reply.ID)
		if err != nil {
			return atStage("find_reply", err)
		}
		if found == "" {
			return atStage("find_reply", errUnknownWrite)
		}
		intent.Phase = IntentAcknowledged
		return atStage("ack_reply", r.queue.SetIntent(ctx, claim, intent))
	}
	if !r.remote.SilentNotesAvailable() {
		return atStage("prepare_reply", mirror.ErrSilentNotesUnavailable)
	}
	if intent.Kind == "" {
		intent = WriteIntent{Kind: ReplyWrite, Phase: IntentPrepared, ReplyID: reply.ID}
		if err := r.queue.SetIntent(ctx, claim, intent); err != nil {
			return atStage("prepare_reply", err)
		}
	}
	intent.Phase = IntentResultUnknown
	if err := r.queue.SetIntent(ctx, claim, intent); err != nil {
		return atStage("prepare_reply", err)
	}
	if _, err := r.remote.AddReply(ctx, cardID, reply); err != nil {
		return atStage("publish_reply", r.deferUnsent(ctx, claim, err))
	}
	intent.Phase = IntentAcknowledged
	return atStage("ack_reply", r.queue.SetIntent(ctx, claim, intent))
}

func (r roundResult) incomplete() error {
	if r.Pending == 0 {
		return nil
	}
	return fmt.Errorf("round incomplete with %d pending candidates", r.Pending)
}
