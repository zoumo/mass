package dws

import (
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"

	massevents "github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
	"github.com/zoumo/mass/superagent/triggers/internal/trigger"
)

type dwsEvent struct {
	Type           string            `json:"type"`
	EventID        string            `json:"event_id"`
	MessageID      string            `json:"message_id"`
	ConversationID string            `json:"conversation_id"`
	Sender         string            `json:"sender"`
	SenderID       string            `json:"sender_open_dingtalk_id"`
	Content        string            `json:"content"`
	EventTime      int64             `json:"event_time"`
	Quoted         json.RawMessage   `json:"quoted_message"`
	Forward        []json.RawMessage `json:"forward_messages"`
}

var (
	errSelfDirect = errors.New("self_direct_ignored")
	errUnmatched  = errors.New("message_rule_unmatched")
)

var dwsTextEscaper = strings.NewReplacer(
	"<dws-source>", "&lt;dws-source&gt;", "</dws-source>", "&lt;/dws-source&gt;",
	"<group-context>", "&lt;group-context&gt;", "</group-context>", "&lt;/group-context&gt;",
)

type nativeReplyTarget struct {
	Type           string            `json:"type"`
	ConversationID string            `json:"conversationId"`
	MessageID      string            `json:"messageId"`
	ActorID        string            `json:"actorId"`
	Address        map[string]string `json:"address"`
}

type nativeMessageRef struct {
	ConversationID string `json:"conversation_id"`
	MessageID      string `json:"message_id"`
}

type queuedSubmission struct {
	coreclient.TriggerSubmission
	ConversationID string            `json:"conversationId"`
	RootMessageID  string            `json:"rootMessageId"`
	MatchText      string            `json:"matchText,omitempty"`
	SelfSent       bool              `json:"selfSent,omitempty"`
	Quote          *nativeMessageRef `json:"quote,omitempty"`
	Prepared       bool              `json:"prepared,omitempty"`
	QuoteVerified  bool              `json:"quoteVerified,omitempty"`
	ReleaseReason  string            `json:"releaseReason,omitempty"`
}

func dwsThreadID(source, accountID, conversationID, rootMessageID string) string {
	escape := func(value string) string { return strings.ReplaceAll(url.PathEscape(value), ":", "%3A") }
	return escape(source) + ":" + escape(accountID) + ":" + escape(conversationID) + ":" + escape(rootMessageID)
}

func quoteRef(raw json.RawMessage, conversationID string) *nativeMessageRef {
	var ref nativeMessageRef
	if json.Unmarshal(raw, &ref) != nil || !validNativeID(ref.MessageID) {
		return nil
	}
	if ref.ConversationID == "" {
		ref.ConversationID = conversationID
	}
	if ref.ConversationID != conversationID {
		return nil
	}
	return &ref
}

func normalize(line []byte, c dwsConfig, target subscription) (queuedSubmission, error) {
	var e dwsEvent
	if err := json.Unmarshal(line, &e); err != nil {
		return queuedSubmission{}, errors.New("malformed_ndjson")
	}
	if e.Type != target.eventKey {
		return queuedSubmission{}, errors.New("unsupported_event_type")
	}
	if !validNativeID(e.MessageID) || !validNativeID(e.ConversationID) || !validNativeID(e.SenderID) {
		return queuedSubmission{}, errors.New("missing_native_identity")
	}
	var rules []matchRule
	selfSent := false
	switch {
	case target.group != nil:
		if e.ConversationID != target.group.ConversationID {
			return queuedSubmission{}, errors.New("conversation_not_allowed")
		}
		rules = target.group.Match
	case c.SelfChat != nil && e.ConversationID == c.SelfChat.ConversationID:
		if e.SenderID != c.SelfID {
			return queuedSubmission{}, errors.New("unexpected_self_chat_sender")
		}
		selfSent = true
		rules = c.SelfChat.Match
	case target.eventKey == directEvent:
		if e.SenderID == c.SelfID {
			return queuedSubmission{}, errSelfDirect
		}
		rules = c.Direct.Match
	default:
		return queuedSubmission{}, errors.New("conversation_not_allowed")
	}
	if strings.TrimSpace(e.Content) == "" {
		return queuedSubmission{}, errors.New("unsupported_or_empty_content")
	}
	quote := quoteRef(e.Quoted, e.ConversationID)
	if quote != nil && quote.MessageID == e.MessageID {
		quote = nil
	}
	if quote == nil && !matchesText(rules, e.Content) {
		return queuedSubmission{}, errUnmatched
	}
	text := e.Content
	var reply nativeReplyTarget
	chatType := "direct"
	if target.group != nil {
		chatType = "group"
		selfSent = e.SenderID == c.SelfID
		reply = nativeReplyTarget{
			Type: "dws", ConversationID: e.ConversationID, MessageID: e.MessageID,
			ActorID: e.SenderID, Address: map[string]string{"groupOpenConversationId": e.ConversationID, "senderOpenDingtalkId": e.SenderID},
		}
		if strings.TrimSpace(target.group.Prompt) != "" {
			text = "<dws-source>\n" + dwsTextEscaper.Replace(e.Content) + "\n</dws-source>\n\n<group-context>\n" +
				"群聊配置补充上下文\n" + dwsTextEscaper.Replace(target.group.Prompt) + "\n</group-context>"
		}
	} else {
		reply = nativeReplyTarget{
			Type: "dws", ConversationID: e.ConversationID, MessageID: e.MessageID,
			ActorID: e.SenderID, Address: map[string]string{"peerOpenDingtalkId": e.SenderID, "senderOpenDingtalkId": e.SenderID},
		}
	}
	var at time.Time
	if e.EventTime > 0 {
		at = time.UnixMilli(e.EventTime)
	}
	meta := map[string]any{"chatType": chatType, "senderOpenDingtalkId": e.SenderID, "eventId": e.EventID}
	if len(e.Forward) > 0 {
		meta["forwardMessages"] = e.Forward
	}
	if len(e.Quoted) > 0 {
		meta["quotedMessage"] = e.Quoted
	}
	author := e.SenderID
	if displayName := strings.Join(strings.Fields(e.Sender), " "); displayName != "" && displayName != e.SenderID && displayName != "null" {
		author = displayName + " (" + e.SenderID + ")"
	}
	ret := queuedSubmission{
		TriggerSubmission: coreclient.TriggerSubmission{
			OperationID: "dws-message:" + e.MessageID,
			Message: coreclient.TriggerMessage{
				SourceMessageID: e.MessageID,
				ThreadID:        dwsThreadID(c.Source, c.AccountID, e.ConversationID, e.MessageID),
				Content:         []massevents.ContentBlock{trigger.SourceText(text, author, at)},
			},
		},
		ConversationID: e.ConversationID,
		RootMessageID:  e.MessageID,
		SelfSent:       selfSent,
		Quote:          quote,
	}
	if quote != nil {
		ret.MatchText = e.Content
	}
	raw, err := json.Marshal(reply)
	if err != nil {
		return queuedSubmission{}, err
	}
	ret.ReplyTarget = raw
	if len(meta) != 0 {
		raw, err := json.Marshal(meta)
		if err != nil {
			return queuedSubmission{}, err
		}
		ret.Message.Meta = raw
	}
	return ret, nil
}

func decodeQueuedSubmission(raw []byte) (queuedSubmission, error) {
	var submission queuedSubmission
	if err := json.Unmarshal(raw, &submission); err != nil {
		return submission, err
	}
	if submission.OperationID == "" || submission.Message.ThreadID == "" || len(submission.Message.Content) == 0 ||
		!validNativeID(submission.Message.SourceMessageID) || !validNativeID(submission.ConversationID) || !validNativeID(submission.RootMessageID) ||
		(submission.Quote != nil && strings.TrimSpace(submission.MatchText) == "") {
		return queuedSubmission{}, errors.New("invalid DWS queue record")
	}
	return submission, nil
}

func (s queuedSubmission) nativeReply() *nativeReplyTarget {
	var target nativeReplyTarget
	if json.Unmarshal(s.ReplyTarget, &target) != nil {
		return nil
	}
	return &target
}

func (s queuedSubmission) wirePayload() ([]byte, error) {
	wire := s.TriggerSubmission
	if s.QuoteVerified && s.Quote != nil {
		wire.Message.Content = append(slices.Clone(wire.Message.Content), massevents.Text("Quoted message: "+s.Quote.MessageID))
	}
	return json.Marshal(wire)
}
