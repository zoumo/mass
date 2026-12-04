package corefixture

import (
	"github.com/zoumo/mass/superagent/pkg/core"
)

func Human(reason string) core.BlockerInput {
	return core.BlockerInput{Kind: "human", Reason: reason}
}

func Dependency(ticket core.Ticket) core.BlockerInput {
	return core.BlockerInput{Kind: "dependency", Reason: "Waiting for prerequisite results", DependencyTicketID: ticket.ID}
}
