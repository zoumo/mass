package corefixture

func CompleteIssue(op string, revision int, messageID string) map[string]any {
	return map[string]any{"operationId": op, "expectedRevision": revision, "content": MarkdownReply("Verified"), "refs": []map[string]string{{"kind": "trigger_message", "id": messageID}}}
}

func CancelIssue(op string, revision int) map[string]any {
	return map[string]any{"operationId": op, "expectedRevision": revision, "content": MarkdownReply("Stop work")}
}

func ReopenIssue(op string, revision int) map[string]any {
	return map[string]any{"operationId": op, "expectedRevision": revision}
}
