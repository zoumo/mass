package dws

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"
)

const (
	dwsQuoteMaxHops  = 16
	dwsQuoteTimeout  = 10 * time.Second
	dwsQuoteAttempts = 3
)

type discussionThread struct {
	id            string
	rootID        string
	quoteVerified bool
}

type dwsHistoryMessage struct {
	MessageID      string          `json:"messageId"`
	ConversationID string          `json:"conversationId"`
	Quoted         json.RawMessage `json:"quotedMessage"`
}

// resolveDiscussion finds a confirmed local discussion or follows DWS history to its root.
func (q dwsQueue) resolveDiscussion(ctx context.Context, c dwsConfig, s queuedSubmission) (thread discussionThread, alreadyForwarded bool, reason string, err error) {
	for attempt := 1; attempt <= dwsQuoteAttempts; attempt++ {
		walkCtx, cancel := context.WithTimeout(ctx, dwsQuoteTimeout)
		thread, alreadyForwarded, reason, err = q.walkQuote(walkCtx, c, s)
		cancel()
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			reason, err = "dws_quote_lookup_unavailable", nil
		}
		if err != nil || reason != "dws_quote_lookup_unavailable" || attempt == dwsQuoteAttempts {
			return thread, alreadyForwarded, reason, err
		}
		if !pause(ctx, time.Duration(c.RetryMillis)*time.Millisecond<<uint(attempt-1)) {
			break
		}
	}
	return thread, alreadyForwarded, reason, err
}

func (q dwsQueue) walkQuote(ctx context.Context, c dwsConfig, s queuedSubmission) (discussionThread, bool, string, error) {
	seen := map[string]bool{s.Message.SourceMessageID: true}
	ref := *s.Quote
	for range dwsQuoteMaxHops {
		if err := ctx.Err(); err != nil {
			return discussionThread{}, false, "", err
		}
		if seen[ref.MessageID] {
			return discussionThread{}, false, "quote_cycle", nil
		}
		seen[ref.MessageID] = true

		thread, err := q.forwarded(ctx, ref, true)
		if ctx.Err() != nil {
			return discussionThread{}, false, "", ctx.Err()
		}
		if err != nil {
			return discussionThread{}, false, "", err
		}
		if thread.id != "" {
			thread.quoteVerified = true
			return thread, true, "forwarded_discussion", nil
		}

		result, ok := dwsCall(ctx, c, "chat", "+messages-mget", "--msg-ids", ref.MessageID, "--no-reactions", "--no-threads")
		if !ok || result.Complete == nil || !*result.Complete {
			switch result.errorReason() {
			case "not_found", "message_not_found", "permission_denied", "forbidden":
				return discussionThread{}, false, "quote_ancestor_unavailable", nil
			}
			return discussionThread{}, false, "dws_quote_lookup_unavailable", nil
		}
		if len(result.Messages) != 1 || result.Messages[0].MessageID != ref.MessageID {
			return discussionThread{}, false, "quote_ancestor_unavailable", nil
		}
		message := result.Messages[0]
		if message.ConversationID != ref.ConversationID {
			return discussionThread{}, false, "quote_conversation_mismatch", nil
		}
		if len(message.Quoted) == 0 || bytes.Equal(message.Quoted, []byte("null")) {
			return discussionThread{
				id:     dwsThreadID(c.Source, c.AccountID, ref.ConversationID, message.MessageID),
				rootID: message.MessageID, quoteVerified: true,
			}, false, "dws_quote_root", nil
		}

		var parent struct {
			MessageID      string `json:"messageId"`
			ConversationID string `json:"conversationId"`
		}
		if json.Unmarshal(message.Quoted, &parent) == nil && validNativeID(parent.MessageID) {
			if parent.ConversationID != "" && parent.ConversationID != ref.ConversationID {
				return discussionThread{}, false, "quote_conversation_mismatch", nil
			}
			ref.MessageID = parent.MessageID
			continue
		}
		return discussionThread{}, false, "quote_reference_invalid", nil
	}
	return discussionThread{}, false, "quote_depth_exceeded", nil
}
