package corefixture

import (
	"github.com/zoumo/mass/superagent/pkg/core"
)

func Human(reason string) core.BlockerInput {
	return core.BlockerInput{Kind: "human", Reason: reason}
}

func Dependency(issue core.Issue) core.BlockerInput {
	return core.BlockerInput{Kind: "dependency", Reason: "Waiting for prerequisite results", DependencyIssueID: issue.ID}
}
