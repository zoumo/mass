package mirror

import (
	"context"
	"strings"
	"time"
)

const notePageSize = "20"

type comment struct {
	ID        string `json:"id"`
	IssueID   string `json:"issue_id"`
	ParentID  string `json:"parent_id"`
	Content   string `json:"content"`
	Truncated bool   `json:"content_truncated"`
}

func (m *CLI) SilentNotesAvailable() bool {
	return m.silentNote
}

// AddReply posts one standalone note. The caller must first record a durable
// intent for this card and Reply ID. On any uncertain result, use FindReply.
func (m *CLI) AddReply(ctx context.Context, cardID string, reply Reply) (string, error) {
	if err := m.validateReply(cardID, reply.ID); err != nil {
		return "", err
	}
	if !m.silentNote {
		return "", ErrSilentNotesUnavailable
	}
	var receipt comment
	if _, err := m.request(ctx, &receipt, renderReply(reply), "issue", "comment", "add", cardID,
		"--content-stdin", "--output", "json"); err != nil {
		return "", err
	}
	if receipt.IssueID != cardID || receipt.ParentID != "" || !fullUUID(receipt.ID) {
		return "", ErrReceipt
	}
	return receipt.ID, nil
}

// FindReply returns the ID of a top-level note with exactly the Reply marker.
// A successful empty result is a lack of confirmation, not permission to repost.
func (m *CLI) FindReply(ctx context.Context, cardID, replyID string) (string, error) {
	if err := m.validateReply(cardID, replyID); err != nil {
		return "", err
	}
	var match string
	var cursor threadCursor
	seen := make(map[threadCursor]bool)
	for {
		args := []string{"issue", "comment", "list", cardID, "--recent", notePageSize, "--summary", "--output", "json"}
		if cursor != (threadCursor{}) {
			args = append(args, "--before", cursor.at, "--before-id", cursor.id)
		}
		var items []comment
		stderr, err := m.request(ctx, &items, "", args...)
		if err != nil {
			return "", err
		}
		for _, item := range items {
			if item.ParentID != "" || !hasReplyMarker(item.Content, replyID) {
				continue
			}
			if item.IssueID != cardID || !fullUUID(item.ID) {
				return "", ErrReceipt
			}
			// A preview cut within the marker cannot confirm an exact line.
			if item.Truncated && !strings.Contains(strings.TrimPrefix(item.Content, "/note\n\n"), "\n") {
				return "", ErrReceipt
			}
			if match != "" && match != item.ID {
				return "", ErrAmbiguous
			}
			match = item.ID
		}
		cursor, err = nextThreadCursor(stderr)
		if err != nil {
			return "", err
		}
		if cursor == (threadCursor{}) {
			return match, nil
		}
		if len(items) == 0 || seen[cursor] {
			return "", ErrReceipt
		}
		seen[cursor] = true
	}
}

func (m *CLI) validateReply(cardID, replyID string) error {
	if m.target.WorkspaceID == "" || !fullUUID(cardID) {
		return ErrTarget
	}
	// The complete marker and newline must fit in the 200-rune summary.
	if replyID == "" || len("/note\n\n"+replyMarker(replyID)+"\n") > 200 {
		return ErrReceipt
	}
	return nil
}

func hasReplyMarker(content, replyID string) bool {
	rest, ok := strings.CutPrefix(content, "/note\n\n")
	line, _, _ := strings.Cut(rest, "\n")
	return ok && line == replyMarker(replyID)
}

type threadCursor struct {
	at string
	id string
}

func nextThreadCursor(stderr []byte) (threadCursor, error) {
	var cursor threadCursor
	for line := range strings.SplitSeq(string(stderr), "\n") {
		value, ok := strings.CutPrefix(strings.TrimSpace(line), "Next thread cursor:")
		if !ok {
			continue
		}
		fields := strings.Fields(value)
		if len(fields) != 4 || fields[0] != "--before" || fields[2] != "--before-id" ||
			!fullUUID(fields[3]) || cursor != (threadCursor{}) {
			return threadCursor{}, ErrReceipt
		}
		if _, err := time.Parse(time.RFC3339Nano, fields[1]); err != nil {
			return threadCursor{}, ErrReceipt
		}
		cursor = threadCursor{at: fields[1], id: fields[3]}
	}
	return cursor, nil
}
