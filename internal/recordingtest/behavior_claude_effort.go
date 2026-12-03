package recordingtest

import (
	"testing"

	"github.com/stretchr/testify/require"
)

type claudeEffortEvent struct {
	kind      string
	outcome   any
	effort    any
	ultracode any
	session   any
	failed    any
}

type claudeEffortTrace struct {
	started  bool
	requests map[string]string
	events   []claudeEffortEvent
}

func (c *claudeEffortTrace) observe(direction string, wire map[string]any) {
	kind, _ := wire["type"].(string)
	switch {
	case direction == "c2s" && kind == "user":
		c.started = true
		c.events = append(c.events, claudeEffortEvent{kind: "input"})
	case direction == "s2c" && kind == "result":
		c.events = append(c.events, claudeEffortEvent{kind: "result", outcome: wire["subtype"], session: wire["session_id"], failed: wire["is_error"]})
	case c.started && direction == "c2s" && kind == "control_request":
		c.recordRequest(wire)
	case direction == "s2c" && kind == "control_response":
		c.recordResponse(object(wire, "response"))
	}
}

func (c *claudeEffortTrace) recordRequest(wire map[string]any) {
	request := object(wire, "request")
	subtype, _ := request["subtype"].(string)
	settings := object(request, "settings")
	_, hasEffort := settings["effortLevel"]
	if subtype != "get_settings" && (subtype != "apply_flag_settings" || !hasEffort) {
		return
	}
	id := nativeRequestID(wire["request_id"])
	if id != "" {
		c.requests[id] = subtype
	}
	c.events = append(c.events, claudeEffortEvent{kind: subtype, effort: settings["effortLevel"], ultracode: settings["ultracode"]})
}

func (c *claudeEffortTrace) recordResponse(response map[string]any) {
	id := nativeRequestID(response["request_id"])
	subtype, ok := c.requests[id]
	if !ok {
		return
	}
	event := claudeEffortEvent{kind: subtype + " response", outcome: response["subtype"]}
	if subtype == "get_settings" {
		applied := object(object(response, "response"), "applied")
		event.effort, event.ultracode = applied["effort"], applied["ultracode"]
	}
	c.events = append(c.events, event)
	delete(c.requests, id)
}

func (c *claudeEffortTrace) assertChange(t *testing.T, plan behaviorPlan, sessionID string) {
	t.Helper()
	require.Len(t, c.events, 10, "native effort request, acceptance and settings readback must occur between two complete turns")
	before, update, after := c.events[3], c.events[4], c.events[7]
	beforeUltra, ok := before.ultracode.(bool)
	require.True(t, ok, "preflight must report applied.ultracode")
	updateUltra, ok := update.ultracode.(bool)
	require.True(t, ok, "effort update must include ultracode")
	require.Equal(t, []claudeEffortEvent{
		{kind: "input"},
		{kind: "result", outcome: "success", session: sessionID, failed: false},
		{kind: "get_settings"},
		{kind: "get_settings response", outcome: "success", effort: plan.Effort, ultracode: beforeUltra},
		{kind: "apply_flag_settings", effort: plan.OtherEffort, ultracode: updateUltra},
		{kind: "apply_flag_settings response", outcome: "success"},
		{kind: "get_settings"},
		{kind: "get_settings response", outcome: "success", effort: plan.OtherEffort, ultracode: updateUltra},
		{kind: "input"},
		{kind: "result", outcome: "success", session: sessionID, failed: false},
	}, c.events, "native effort trace for session %s, applied effort after update: %v", sessionID, after.effort)
}
