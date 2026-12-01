package dws

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
)

const (
	feedbackStateVersion = 4
	thinkingEmoji        = "思考"
	thinkingEmojiID      = "emotion_040"
	doneEmoji            = "Done"
	doneEmojiID          = "emotion_193"
	feedbackMaxAttempts  = 5

	feedbackAwaiting   = "awaiting_admission"
	feedbackReady      = "ready"
	feedbackThinking   = "thinking"
	feedbackAddingDone = "adding_ok" // Preserve the stored phase name.
	feedbackClearing   = "clearing_thinking"
	feedbackDone       = "done"
	feedbackSuppressed = "suppressed"
)

type feedbackRecord struct {
	Channel       nativeReplyTarget `json:"channel"`
	ObservedAt    time.Time         `json:"observedAt"`
	Phase         string            `json:"phase"`
	OutboxIDs     []string          `json:"outboxIds,omitempty"`
	Attempts      int               `json:"attempts,omitempty"`
	NextAttemptAt time.Time         `json:"nextAttemptAt,omitzero"`
}

type feedbackState struct {
	Version int                       `json:"version"`
	Profile string                    `json:"profile"`
	Source  string                    `json:"source"`
	Records map[string]feedbackRecord `json:"records"`
}

type feedbackWorker struct {
	config   dwsConfig
	core     *coreclient.Client
	evidence *sendEvidenceStore
	log      func(string, string)
	wake     chan struct{}
	mu       sync.Mutex
	state    feedbackState
}

func openFeedback(c dwsConfig, queue dwsQueue, core *coreclient.Client, evidence *sendEvidenceStore, log func(string, string)) (*feedbackWorker, func(), error) {
	path := c.feedbackPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, nil, errors.New("cannot create DWS feedback state directory")
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, nil, errors.New("cannot open DWS feedback state lock")
	}
	closeLock := func() { _ = lock.Close() }
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		closeLock()
		return nil, nil, errors.New("cannot acquire DWS feedback state lock")
	}
	state := feedbackState{Version: feedbackStateVersion, Profile: c.Profile, Source: c.Source, Records: map[string]feedbackRecord{}}
	file, err := os.Open(path)
	switch {
	case err == nil:
		defer file.Close()
		decoder := json.NewDecoder(file)
		err = decoder.Decode(&state)
		if err != nil || decoder.Decode(new(any)) != io.EOF {
			closeLock()
			return nil, nil, errors.New("invalid DWS feedback state")
		}
		if state.Version != feedbackStateVersion {
			closeLock()
			return nil, nil, errors.New("unsupported DWS feedback state version. Use a fresh run directory")
		}
		if !state.validFor(c) {
			closeLock()
			return nil, nil, errors.New("invalid or mismatched DWS feedback state")
		}
	case !errors.Is(err, os.ErrNotExist):
		closeLock()
		return nil, nil, errors.New("cannot read DWS feedback state")
	}
	// A stop after the queue commit (or an older Trigger) can leave feedback awaiting a rejected admission.
	for key, record := range state.Records {
		if record.Phase != feedbackAwaiting {
			continue
		}
		rejected, err := queue.rejected(record.Channel.MessageID)
		if err != nil {
			closeLock()
			return nil, nil, errors.New("cannot read DWS queue admission for feedback")
		}
		if rejected {
			state.Records[key] = record.withPhase(feedbackSuppressed)
		}
	}
	w := &feedbackWorker{config: c, core: core, evidence: evidence, log: log, wake: make(chan struct{}, 1), state: state}
	if err := w.save(); err != nil {
		closeLock()
		return nil, nil, errors.New("cannot initialize DWS feedback state")
	}
	return w, closeLock, nil
}

func (s feedbackState) validFor(c dwsConfig) bool {
	if s.Profile != c.Profile || s.Source != c.Source || s.Records == nil {
		return false
	}
	for key, record := range s.Records {
		switch record.Phase {
		case feedbackAwaiting, feedbackReady, feedbackThinking, feedbackAddingDone, feedbackClearing, feedbackDone, feedbackSuppressed:
		default:
			return false
		}
		if key != feedbackKey(record.Channel) || record.ObservedAt.IsZero() {
			return false
		}
	}
	return true
}

func (w *feedbackWorker) save() error {
	path := w.config.feedbackPath()
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	file, err := os.CreateTemp(dir.Name(), ".dws-feedback-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if err := json.NewEncoder(file).Encode(w.state); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	return dir.Sync()
}

func feedbackKey(c nativeReplyTarget) string {
	return c.ConversationID + "\x00" + c.MessageID
}

func (w *feedbackWorker) notify() {
	if w != nil {
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}
}

func (w *feedbackWorker) remember(target *nativeReplyTarget, observedAt time.Time) error {
	if w == nil || target == nil {
		return nil
	}
	channel := *target
	if _, allowed := replyTarget(w.config, channel); !allowed {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	key := feedbackKey(channel)
	if _, found := w.state.Records[key]; found {
		return nil
	}
	w.state.Records[key] = feedbackRecord{
		Channel: channel, ObservedAt: observedAt, Phase: feedbackAwaiting,
	}
	if err := w.save(); err != nil {
		delete(w.state.Records, key)
		return err
	}
	return nil
}

func (w *feedbackWorker) recordAdmission(target *nativeReplyTarget, receipt coreclient.Receipt) error {
	if w == nil || target == nil {
		return nil
	}
	key := feedbackKey(*target)
	w.mu.Lock()
	record, found := w.state.Records[key]
	w.mu.Unlock()
	if !found || record.Phase != feedbackAwaiting {
		return nil
	}
	if err := w.setPhase(key, feedbackAwaiting, admittedFeedback(record, receipt, receipt.Duplicate || receipt.Status == "duplicate")); err != nil {
		return err
	}
	w.notify()
	return nil
}

func admittedFeedback(record feedbackRecord, receipt coreclient.Receipt, checkAge bool) string {
	// A duplicate can be the receipt for our own lost submission. Only older
	// admissions predate the durable local intent and must stay untouched. A
	// fresh POST receipt needs no comparison between the Core and Trigger clocks.
	if checkAge {
		accepted, err := time.Parse(time.RFC3339Nano, receipt.AcceptedAt)
		if err != nil || accepted.Before(record.ObservedAt) {
			return feedbackSuppressed
		}
	}
	return feedbackReady
}

func (w *feedbackWorker) trackReply(channel nativeReplyTarget, id string) error {
	if w == nil {
		return nil
	}
	key := feedbackKey(channel)
	w.mu.Lock()
	defer w.mu.Unlock()
	record, found := w.state.Records[key]
	if !found || record.Phase == feedbackDone || record.Phase == feedbackSuppressed || slices.Contains(record.OutboxIDs, id) {
		return nil
	}
	original := record
	record.OutboxIDs = append(record.OutboxIDs, id)
	w.state.Records[key] = record
	if err := w.save(); err != nil {
		w.state.Records[key] = original
		return err
	}
	return nil
}

func (record feedbackRecord) withPhase(next string) feedbackRecord {
	record.Phase = next
	record.Attempts, record.NextAttemptAt = 0, time.Time{}
	if next == feedbackDone || next == feedbackSuppressed {
		record.OutboxIDs = nil
	}
	return record
}

func (w *feedbackWorker) setPhase(key, previous, next string) error {
	if next == previous {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	record := w.state.Records[key]
	if record.Phase != previous {
		return nil
	}
	w.state.Records[key] = record.withPhase(next)
	if err := w.save(); err != nil {
		w.state.Records[key] = record
		return err
	}
	if next == feedbackThinking || next == feedbackDone {
		w.log("feedback_"+next, "")
	}
	return nil
}

func (w *feedbackWorker) run(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		w.mu.Lock()
		var pending []feedbackRecord
		for _, record := range w.state.Records {
			hasReply := len(record.OutboxIDs) > 0
			canTry := record.Attempts < feedbackMaxAttempts && !time.Now().Before(record.NextAttemptAt)
			switch record.Phase {
			case feedbackAwaiting:
				pending = append(pending, record)
			case feedbackReady:
				if hasReply || canTry {
					pending = append(pending, record)
				}
			case feedbackThinking:
				if hasReply {
					pending = append(pending, record)
				}
			case feedbackAddingDone, feedbackClearing:
				if canTry {
					pending = append(pending, record)
				}
			}
		}
		w.mu.Unlock()
		slices.SortFunc(pending, func(a, b feedbackRecord) int { return a.ObservedAt.Compare(b.ObservedAt) })
		for _, record := range pending {
			if ctx.Err() != nil {
				return
			}
			next := w.advance(ctx, record)
			if err := w.setPhase(feedbackKey(record.Channel), record.Phase, next); err != nil {
				w.log("feedback_state_failed", "save_phase")
			}
		}
		select {
		case <-ctx.Done():
		case <-w.wake:
		case <-ticker.C:
		}
	}
}

func (w *feedbackWorker) advance(ctx context.Context, record feedbackRecord) string {
	if _, allowed := replyTarget(w.config, record.Channel); !allowed {
		return record.Phase
	}
	if record.Phase == feedbackAwaiting {
		ref := nativeMessageRef{ConversationID: record.Channel.ConversationID, MessageID: record.Channel.MessageID}
		attempt, _ := w.evidence.match(ref, record.ObservedAt)
		if attempt.OutboxID != "" {
			return feedbackSuppressed
		}
		raw, code, _ := w.core.Request(ctx, http.MethodGet, coreclient.TriggerMessagesPath+"?sourceMessageId="+url.QueryEscape(record.Channel.MessageID), nil, 65536)
		var receipt coreclient.Receipt
		if code != "" || json.Unmarshal(raw, &receipt) != nil || receipt.MessageID == "" {
			return feedbackAwaiting
		}
		return admittedFeedback(record, receipt, true)
	}
	switch record.Phase {
	case feedbackReady, feedbackThinking:
		if len(record.OutboxIDs) > 0 && w.replyDelivered(ctx, record) {
			return feedbackAddingDone
		}
		if record.Phase == feedbackReady {
			return w.applyReaction(ctx, record, thinkingEmoji, thinkingEmojiID, true, feedbackThinking)
		}
	case feedbackAddingDone:
		return w.applyReaction(ctx, record, doneEmoji, doneEmojiID, true, feedbackClearing)
	case feedbackClearing:
		return w.applyReaction(ctx, record, thinkingEmoji, thinkingEmojiID, false, feedbackDone)
	}
	return record.Phase
}

func (w *feedbackWorker) applyReaction(ctx context.Context, record feedbackRecord, emoji, emojiID string, add bool, next string) string {
	if record.Attempts >= feedbackMaxAttempts || time.Now().Before(record.NextAttemptAt) {
		return record.Phase
	}
	if err := w.recordReactionAttempt(record.Channel); err != nil {
		w.log("feedback_state_failed", "record_reaction_attempt")
		return record.Phase
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	present, known := readEmotion(ctx, w.config, record.Channel.MessageID, emoji, emojiID)
	if known && present == add {
		return next
	}
	command := "+messages-add-emoji"
	if !add {
		command = "+messages-remove-emoji"
	}
	result, ok := dwsCall(ctx, w.config, "chat", command, "--conversation-id", record.Channel.ConversationID,
		"--msg-id", record.Channel.MessageID, "--emoji", emoji, "--yes")
	// The write targets the authenticated profile. Readback can contain only display names.
	if ok && result.Success != nil && *result.Success && result.Error == nil && result.ErrorCode == "" {
		return next
	}
	present, known = readEmotion(ctx, w.config, record.Channel.MessageID, emoji, emojiID)
	if known && present == add {
		return next
	}
	reason := "write_unconfirmed"
	if record.Attempts+1 == feedbackMaxAttempts {
		reason = "attempts_exhausted"
	}
	w.log("feedback_reaction_failed", reason)
	return record.Phase
}

func (w *feedbackWorker) recordReactionAttempt(channel nativeReplyTarget) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	key := feedbackKey(channel)
	record := w.state.Records[key]
	original := record
	record.Attempts++
	record.NextAttemptAt = time.Now().UTC().Add(time.Second)
	w.state.Records[key] = record
	if err := w.save(); err != nil {
		w.state.Records[key] = original
		return err
	}
	return nil
}

func (w *feedbackWorker) replyDelivered(ctx context.Context, record feedbackRecord) bool {
	var terminalFailures []string
	for _, id := range record.OutboxIDs {
		raw, code, _ := w.core.Request(ctx, http.MethodGet, outboxDeliveryPath(id), nil, 65536)
		var item outboxItem
		if code != "" || json.Unmarshal(raw, &item) != nil || item.ID != id {
			continue
		}
		if item.Status == "sent" && w.evidence.hasSent(id, record.Channel.ConversationID) {
			return true
		}
		if item.Status == "failed" && item.Receipt != nil && item.Receipt.RetryAt == "" {
			terminalFailures = append(terminalFailures, id)
		}
	}
	if len(terminalFailures) > 0 {
		w.forgetFailedReplies(record.Channel, terminalFailures)
	}
	return false
}

func (w *feedbackWorker) forgetFailedReplies(channel nativeReplyTarget, failures []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	key := feedbackKey(channel)
	record := w.state.Records[key]
	original := record
	record.OutboxIDs = slices.DeleteFunc(slices.Clone(record.OutboxIDs), func(id string) bool {
		return slices.Contains(failures, id)
	})
	w.state.Records[key] = record
	if err := w.save(); err != nil {
		w.state.Records[key] = original
		w.log("feedback_state_failed", "forget_failed_replies")
	}
}

func readEmotion(ctx context.Context, c dwsConfig, messageID, emoji, emojiID string) (present, known bool) {
	result, ok := dwsCall(ctx, c, "chat", "message", "list-emotion-replies", "--msg-ids", messageID)
	var body struct {
		Messages []struct {
			MessageID string `json:"openMessageId"`
			Reactions []struct {
				ID    string            `json:"emotionId"`
				Emoji string            `json:"emoji"`
				Users []json.RawMessage `json:"replyUsers"`
			} `json:"emotionReplyList"`
		} `json:"messages"`
	}
	if !ok || (result.Success != nil && !*result.Success) || result.Error != nil || json.Unmarshal(result.Result, &body) != nil ||
		len(body.Messages) != 1 || body.Messages[0].MessageID != messageID || body.Messages[0].Reactions == nil {
		return false, false
	}
	known = true
	for _, reaction := range body.Messages[0].Reactions {
		if reaction.ID != emojiID && reaction.Emoji != emojiID && reaction.Emoji != emoji {
			continue
		}
		if reaction.Users == nil {
			return false, false
		}
		for _, user := range reaction.Users {
			owned, identified := emojiByProfile(c, user)
			if owned {
				return true, true
			}
			known = known && identified
		}
	}
	return false, known
}

func emojiByProfile(c dwsConfig, user json.RawMessage) (owned, identified bool) {
	var id string
	if json.Unmarshal(user, &id) == nil && id != "" {
		owned := id == c.SelfID || id == c.AccountID
		return owned, owned
	}
	var identity struct {
		OpenID  string `json:"openDingTalkId"`
		Account string `json:"userId"`
	}
	if json.Unmarshal(user, &identity) != nil {
		return false, false
	}
	if identity.OpenID != "" {
		return identity.OpenID == c.SelfID, true
	}
	return identity.Account != "" && identity.Account == c.AccountID, identity.Account != ""
}
