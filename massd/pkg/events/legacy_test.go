package events_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
)

func TestLegacyEventSchemaIsClassifiedBeforeUnionDecode(t *testing.T) {
	for name, wire := range map[string]string{
		"removed plan":                  `{"eventId":"01234567-89ab-4cde-8fab-0123456789ab","namespace":"one","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"plan","type":"agent.plan","payload":{"planId":"plan-1","entries":[]}}`,
		"tool call without identity":    `{"eventId":"01234567-89ab-4cde-8fab-0123456789ab","namespace":"one","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_call","payload":{"id":"tool","kind":"execute","name":"Bash","rawInput":{}}}`,
		"tool result without identity":  `{"eventId":"01234567-89ab-4cde-8fab-0123456789ab","namespace":"one","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_result","payload":{"id":"tool","kind":"execute","name":"Bash","status":"completed"}}`,
		"tool call with null provider":  `{"eventId":"01234567-89ab-4cde-8fab-0123456789ab","namespace":"one","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_call","payload":{"id":"tool","kind":"execute","toolName":"Bash","provider":null,"rawInput":{}}}`,
		"tool result with numeric name": `{"eventId":"01234567-89ab-4cde-8fab-0123456789ab","namespace":"one","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_result","payload":{"id":"tool","kind":"execute","toolName":1,"provider":"agent","status":"completed"}}`,
		"tool call with empty provider": `{"eventId":"01234567-89ab-4cde-8fab-0123456789ab","namespace":"one","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_call","payload":{"id":"tool","kind":"execute","toolName":"Bash","provider":"","rawInput":{}}}`,
		"tool result with empty name":   `{"eventId":"01234567-89ab-4cde-8fab-0123456789ab","namespace":"one","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_result","payload":{"id":"tool","kind":"execute","toolName":"","provider":"agent","status":"completed"}}`,
		"tool call with legacy id":      `{"eventId":"01234567-89ab-4cde-8fab-0123456789ab","namespace":"one","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_call","payload":{"id":"tool","kind":"execute","toolName":"Bash","provider":"agent","rawInput":{}}}`,
		"tool result with legacy id":    `{"eventId":"01234567-89ab-4cde-8fab-0123456789ab","namespace":"one","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_result","payload":{"id":"tool","kind":"execute","toolName":"Bash","provider":"agent","status":"completed"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			var event events.SessionEvent
			err := events.DecodeSessionEvent([]byte(wire), &event)
			require.ErrorIs(t, err, events.ErrLegacyEventSchema)
			var legacy *events.LegacyEventSchemaError
			require.ErrorAs(t, err, &legacy)
		})
	}
}

func TestCurrentToolIdentityIsNotClassifiedAsLegacy(t *testing.T) {
	for name, raw := range map[string]string{
		"tool call":   `{"eventId":"01234567-89ab-4cde-8fab-0123456789ab","namespace":"one","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_call","payload":{"toolCallId":"tool","kind":"execute","toolName":"Bash","provider":"agent","rawInput":{}}}`,
		"tool result": `{"eventId":"01234567-89ab-4cde-8fab-0123456789ab","namespace":"one","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_result","payload":{"toolCallId":"tool","kind":"execute","toolName":"Bash","provider":"agent","status":"completed"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			var event events.SessionEvent
			require.NoError(t, events.DecodeSessionEvent([]byte(raw), &event))
			require.NotErrorIs(t, events.CheckLegacyEventSchema(json.RawMessage(raw)), events.ErrLegacyEventSchema)
		})
	}
}

func TestCorruptToolRecordsAreNotClassifiedAsLegacy(t *testing.T) {
	for name, wire := range map[string]string{
		"missing both id and toolCallId":     `{"eventId":"01234567-89ab-4cde-8fab-0123456789ab","namespace":"one","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_call","payload":{"kind":"execute","toolName":"Bash","provider":"agent","rawInput":{}}}`,
		"empty toolCallId":                   `{"eventId":"01234567-89ab-4cde-8fab-0123456789ab","namespace":"one","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_call","payload":{"toolCallId":"","kind":"execute","toolName":"Bash","provider":"agent","rawInput":{}}}`,
		"empty toolCallId with legacy id":    `{"eventId":"01234567-89ab-4cde-8fab-0123456789ab","namespace":"one","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_result","payload":{"toolCallId":"","id":"tool","kind":"execute","toolName":"Bash","provider":"agent","status":"completed"}}`,
		"null toolCallId with legacy id":     `{"eventId":"01234567-89ab-4cde-8fab-0123456789ab","namespace":"one","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_call","payload":{"toolCallId":null,"id":"tool","kind":"execute","toolName":"Bash","provider":"agent","rawInput":{}}}`,
		"numeric toolCallId":                 `{"eventId":"01234567-89ab-4cde-8fab-0123456789ab","namespace":"one","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_result","payload":{"toolCallId":123,"kind":"execute","toolName":"Bash","provider":"agent","status":"completed"}}`,
		"non-string id without toolCallId":   `{"eventId":"01234567-89ab-4cde-8fab-0123456789ab","namespace":"one","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_call","payload":{"id":123,"kind":"execute","toolName":"Bash","provider":"agent","rawInput":{}}}`,
		"empty string id without toolCallId": `{"eventId":"01234567-89ab-4cde-8fab-0123456789ab","namespace":"one","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_result","payload":{"id":"","kind":"execute","toolName":"Bash","provider":"agent","status":"completed"}}`,
		"null payload":                       `{"eventId":"01234567-89ab-4cde-8fab-0123456789ab","namespace":"one","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_call","payload":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, events.CheckLegacyEventSchema([]byte(wire)))
			var event events.SessionEvent
			err := events.DecodeSessionEvent([]byte(wire), &event)
			require.Error(t, err)
			require.NotErrorIs(t, err, events.ErrLegacyEventSchema)
		})
	}
}
