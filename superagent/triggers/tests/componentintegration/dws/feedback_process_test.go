package dws_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zoumo/mass/superagent/triggers/internal/triggertest"
)

const (
	feedbackAwaiting = "awaiting_admission"
	feedbackReady    = "ready"
	feedbackThinking = "thinking"
	feedbackDone     = "done"
)

func (f *egressFixture) feedbackPhase(conversation, message, expected string) {
	f.t.Helper()
	waitFeedbackPhase(f.t, dwsStatePath(f.Dir), conversation, message, expected)
}

func waitFeedbackPhase(t *testing.T, database, conversation, message, expected string) {
	t.Helper()
	key := conversation + "\x00" + message
	triggertest.Wait(t, message+" feedback phase "+expected, func() bool {
		raw, err := os.ReadFile(database + ".feedback.json")
		var state struct {
			Records map[string]struct {
				Phase string `json:"phase"`
			} `json:"records"`
		}
		return err == nil && json.Unmarshal(raw, &state) == nil && state.Records[key].Phase == expected
	})
}

func (f *egressFixture) emotionsBy(message, user string) []string {
	f.t.Helper()
	path := filepath.Join(f.Dir, "reaction-"+message+".json")
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	var reactions []struct {
		Emoji string   `json:"emoji"`
		Users []string `json:"replyUsers"`
	}
	if err != nil || json.Unmarshal(raw, &reactions) != nil {
		f.t.Fatalf("message %s reactions: %s (%v)", message, raw, err)
	}
	var emotions []string
	for _, reaction := range reactions {
		if slices.Contains(reaction.Users, user) {
			emotions = append(emotions, reaction.Emoji)
		}
	}
	slices.Sort(emotions)
	return emotions
}

func (f *egressFixture) requireEmotion(message, emoji string) {
	f.t.Helper()
	got := f.emotionsBy(message, "self")
	if emoji == "" && len(got) == 0 || slices.Equal(got, []string{emoji}) {
		return
	}
	f.t.Fatalf("message %s reactions %v, want %q", message, got, emoji)
}

func TestDWSFeedbackRecoversNativeQuoteAndLostReactionReceipts(t *testing.T) {
	t.Parallel()
	f := newEgressFixture(t, false)
	f.feed(1, "self-question", "self", "request")
	f.feed(2, "peer-question", "peer", "request")
	triggertest.Write(t, filepath.Join(f.Dir, "reaction-self-question.json"),
		[]byte(`[{"emoji":"思考","replyUsers":["other"]},{"emoji":"Done","replyUsers":["other"]}]`))
	first := f.trigger(f.Endpoint)
	first.Endpoint(t, "statusEndpoint")
	f.feedbackPhase(fixtureSelfConversation, "self-question", feedbackThinking)
	f.feedbackPhase(egressConversation, "peer-question", feedbackThinking)
	f.requireEmotion("self-question", "思考")
	f.requireEmotion("peer-question", "思考")

	selfReply := f.reply("self-question", "answer")
	task := f.waitTask(selfReply)
	f.requireEmotion("self-question", "思考")
	killAdapter(t, first)
	blockRemove := filepath.Join(f.Dir, "block-reaction-remove-self-question")
	triggertest.Write(t, blockRemove, nil)
	f.settle(task, fixtureSelfConversation, "self-answer")
	restarted := f.trigger(f.Endpoint)
	restarted.Endpoint(t, "statusEndpoint")
	triggertest.Wait(t, "added own Done with 思考 still attached", func() bool {
		return slices.Equal(f.emotionsBy("self-question", "self"), []string{"Done", "思考"})
	})
	killAdapter(t, restarted)
	if err := os.Remove(blockRemove); err != nil {
		t.Fatal(err)
	}
	resumed := f.trigger(f.Endpoint)
	resumed.Endpoint(t, "statusEndpoint")
	f.feedbackPhase(fixtureSelfConversation, "self-question", feedbackDone)
	f.requireEmotion("self-question", "Done")
	f.requireEmotion("peer-question", "思考")
	if got := f.emotionsBy("self-question", "other"); !slices.Equal(got, []string{"Done", "思考"}) {
		t.Fatalf("another user's reactions changed: %v", got)
	}
	if calls := f.calls(false); len(calls) != 1 ||
		!strings.Contains(strings.Join(calls[0], " "), "--group "+fixtureSelfConversation+" --message-id self-question --ref-sender self") {
		t.Fatalf("expected exactly one native self quote after recovery: %v", calls)
	}

	triggertest.Write(t, filepath.Join(f.Dir, "send-result.json"), []byte(`{"success":false,"error":{"reason":"permission_denied"}}`))
	peerReply := f.reply("peer-question", "peer reply")
	triggertest.Wait(t, "peer reply rejected", func() bool { return f.outbox(peerReply).Status == "failed" })
	f.requireEmotion("peer-question", "思考")
	if calls := f.calls(false); len(calls) != 2 ||
		!strings.Contains(strings.Join(calls[1], " "), "--open-dingtalk-id peer --group "+egressConversation+" --message-id peer-question --ref-sender peer") {
		t.Fatalf("expected the peer's own message as the native quote target: %v", calls)
	}

	block := filepath.Join(f.Dir, "block-reaction-peer-delayed")
	triggertest.Write(t, block, nil)
	f.feed(3, "peer-delayed", "peer", "another question")
	f.feedbackPhase(egressConversation, "peer-delayed", feedbackReady)
	delayedReply := f.reply("peer-delayed", "another reply")
	triggertest.Wait(t, "reaction failure does not block native sending", func() bool {
		return f.outbox(delayedReply).Status == "failed"
	})
	f.requireEmotion("peer-delayed", "")
	if err := os.Remove(block); err != nil {
		t.Fatal(err)
	}
	f.feedbackPhase(egressConversation, "peer-delayed", feedbackThinking)
	f.requireEmotion("peer-delayed", "思考")
}

func TestDWSDirectReplyAndFeedback(t *testing.T) {
	t.Parallel()
	f := newEgressFixture(t, false)
	f.feed(1, "direct-request", "peer", "review request")
	trigger := f.trigger(f.Endpoint, func(c *dwsConfig) { c.SelfChat = nil })
	trigger.Endpoint(t, "statusEndpoint")
	f.feedbackPhase(egressConversation, "direct-request", feedbackThinking)
	f.requireEmotion("direct-request", "思考")

	reply := f.reply("direct-request", "review answer")
	task := f.waitTask(reply)
	f.settle(task, egressConversation, "direct-answer")
	f.feedbackPhase(egressConversation, "direct-request", feedbackDone)
	f.requireEmotion("direct-request", "Done")
	if calls := f.calls(false); len(calls) != 1 ||
		!strings.Contains(strings.Join(calls[0], " "), "--open-dingtalk-id peer --group "+egressConversation+" --message-id direct-request --ref-sender peer") {
		t.Fatalf("expected exactly one native direct quote: %v", calls)
	}
}

func TestDWSFeedbackUsesWriteReceiptsWhenReadbackReturnsDisplayNames(t *testing.T) {
	t.Parallel()
	f := newEgressFixture(t, false)
	const message = "display-name-question"
	triggertest.Write(t, filepath.Join(f.Dir, "reaction-display-names-"+message), nil)
	f.feed(1, message, "self", "review request")
	trigger := f.trigger(f.Endpoint)
	trigger.Endpoint(t, "statusEndpoint")
	f.feedbackPhase(fixtureSelfConversation, message, feedbackThinking)
	f.requireEmotion(message, "思考")

	reply := f.reply(message, "review answer")
	task := f.waitTask(reply)
	f.settle(task, fixtureSelfConversation, "display-name-answer")
	f.feedbackPhase(fixtureSelfConversation, message, feedbackDone)
	f.requireEmotion(message, "Done")
}

func TestDWSFeedbackFinishesAfterThinkingAttemptsExhausted(t *testing.T) {
	t.Parallel()
	f := newEgressFixture(t, false)
	const message = "blocked-reaction-question"
	block := filepath.Join(f.Dir, "block-reaction-"+message)
	triggertest.Write(t, block, nil)
	f.feed(1, message, "self", "review request")
	trigger := f.trigger(f.Endpoint)
	trigger.Endpoint(t, "statusEndpoint")
	triggertest.Wait(t, "reaction attempt budget runs out", func() bool {
		return strings.Contains(trigger.Text(), `"reason":"attempts_exhausted"`)
	})
	f.requireEmotion(message, "")
	if err := os.Remove(block); err != nil {
		t.Fatal(err)
	}

	reply := f.reply(message, "review answer")
	task := f.waitTask(reply)
	f.requireEmotion(message, "")
	f.settle(task, fixtureSelfConversation, "blocked-reaction-answer")
	f.feedbackPhase(fixtureSelfConversation, message, feedbackDone)
	f.requireEmotion(message, "Done")
}

func TestDWSGroupFeedbackSuppressesMatchingEchoAndUnmatchedInput(t *testing.T) {
	t.Parallel()
	const group = "CID:test-group"
	f := newEgressFixture(t, false)
	feed := func(n int, id, text string) {
		input := event(id, text)
		input["type"], input["conversation_id"], input["sender_open_dingtalk_id"] = groupEvent, group, "self"
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		triggertest.Write(t, filepath.Join(f.Dir, fmt.Sprintf("event-%03d.json", n)), raw)
	}
	feed(1, "unmatched", "unmatched")
	feed(2, "group-question", "test question")
	feed(3, "group-question", "test question")
	trigger := f.trigger(f.Endpoint, func(c *dwsConfig) {
		c.Direct, c.SelfChat = nil, nil
		prefix := "test "
		match := "question"
		c.Groups = []groupConfig{{ConversationID: group, Match: []matchRule{{Prefix: &prefix}, {Contains: &match}}}}
	})
	trigger.Endpoint(t, "statusEndpoint")
	f.feedbackPhase(group, "group-question", feedbackThinking)
	f.requireEmotion("group-question", "思考")
	id := f.reply("group-question", "test answer")
	task := f.waitTask(id)
	feed(4, "group-answer", "test answer")
	f.assertLocalEcho("group-answer", "held")
	f.requireEmotion("group-answer", "")
	f.settle(task, group, "group-answer")
	f.feedbackPhase(group, "group-question", feedbackDone)
	f.requireEmotion("group-question", "Done")
	f.requireEmotion("group-answer", "")
	f.requireEmotion("unmatched", "")
	f.assertLocalEcho("group-answer", "outbound_echo")
	if calls := f.calls(false); len(calls) != 1 ||
		!strings.Contains(strings.Join(calls[0], " "), "--group "+group+" --message-id group-question --ref-sender self") ||
		strings.Contains(strings.Join(calls[0], " "), "--open-dingtalk-id") {
		t.Fatalf("expected exactly one native group quote: %v", calls)
	}
}
