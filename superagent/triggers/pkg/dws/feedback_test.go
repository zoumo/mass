package dws

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDWSFeedbackRecordKeySeparatesConversationAndMessage(t *testing.T) {
	key := feedbackKey(nativeReplyTarget{ConversationID: "cid:a", MessageID: "b"})
	require.Equal(t, "cid:a\x00b", key)
	require.NotEqual(t, key, feedbackKey(nativeReplyTarget{ConversationID: "cid:", MessageID: "ab"}))
}
