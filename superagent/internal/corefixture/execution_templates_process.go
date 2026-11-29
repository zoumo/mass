package corefixture

import (
	"github.com/zoumo/mass/superagent/pkg/core"
)

var (
	IssueModel  = core.ExecutionProfile{RuntimeRef: "agent", Model: "issue-model", Effort: "medium"}
	ReviewModel = core.ExecutionProfile{RuntimeRef: "agent", Model: "review-model"}
)
