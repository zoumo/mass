package service

import (
	"math"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
)

type tokenAccumulator struct {
	base     *resource.TokenUsage
	current  *resource.TokenUsage
	scope    agent.UsageScope
	lastTurn string
}

func (acc *tokenAccumulator) observe(usage events.UsageUpdate) bool {
	turn, totals := usage.Turn, usage.Totals
	var duplicate bool
	if turn != nil {
		duplicate = turn.TurnID == acc.lastTurn
		acc.lastTurn = turn.TurnID
	}
	switch {
	case totals != nil && totals.TotalTokens != nil:
		value := resource.TokenUsage{TotalTokens: *totals.TotalTokens, CacheReadTokens: totals.CacheReadTokens, CacheWriteTokens: totals.CacheWriteTokens}
		if totals.Scope == agent.UsageScopeAttachment {
			if acc.scope == agent.UsageScopeSession || !addTokens(&value, acc.base) {
				return false
			}
		}
		acc.current = &value
		acc.scope = totals.Scope
	case turn != nil && !duplicate && acc.scope == "":
		value := resource.TokenUsage{TotalTokens: turn.TotalTokens, CacheReadTokens: turn.CacheReadTokens, CacheWriteTokens: turn.CacheWriteTokens}
		if !addTokens(&value, acc.current) {
			return false
		}
		acc.current = &value
	default:
		return false
	}
	return true
}

func addTokens(value, prior *resource.TokenUsage) bool {
	if prior == nil {
		value.CacheReadTokens, value.CacheWriteTokens = nil, nil
		return true
	}
	if value.TotalTokens > math.MaxInt64-prior.TotalTokens {
		return false
	}
	value.TotalTokens += prior.TotalTokens
	value.CacheReadTokens = addCacheTokens(value.CacheReadTokens, prior.CacheReadTokens)
	value.CacheWriteTokens = addCacheTokens(value.CacheWriteTokens, prior.CacheWriteTokens)
	return true
}

func addCacheTokens(current, prior *int64) *int64 {
	if current == nil || prior == nil || *current > math.MaxInt64-*prior {
		return nil
	}
	return new(*current + *prior)
}
