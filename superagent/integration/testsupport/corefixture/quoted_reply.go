package corefixture

type QuotedReplyRecord struct {
	QuotedReply *struct {
		OutboxID string
	} `json:"quotedReply"`
}
