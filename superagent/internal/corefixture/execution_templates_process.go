package corefixture

import (
	"github.com/zoumo/mass/superagent/pkg/core"
)

var (
	TicketModel = core.ExecutionProfile{RuntimeRef: "agent", Model: "ticket-model", Effort: "medium"}
	ReviewModel = core.ExecutionProfile{RuntimeRef: "agent", Model: "review-model"}
)
