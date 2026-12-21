package corefixture

import (
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

var (
	TicketModel = sessionpkg.ExecutionProfile{RuntimeRef: "agent", Model: "ticket-model", Effort: "medium"}
	ReviewModel = sessionpkg.ExecutionProfile{RuntimeRef: "agent", Model: "review-model"}
)
