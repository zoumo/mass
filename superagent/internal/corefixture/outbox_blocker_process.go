package corefixture

import (
	"github.com/zoumo/mass/superagent/pkg/core"
)

type QuotedReplyRecord struct {
	QuotedReply *struct {
		OutboxID   string
		BlockerRef core.BlockerRef
	} `json:"quotedReply"`
}
