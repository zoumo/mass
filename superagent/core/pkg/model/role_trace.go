package model

const (
	TriggerEventArg         = "triggerEventId"
	TriggerEventDescription = "For an action caused by an input event, copy its event_id into triggerEventId. Use the event that prompted this action, not a Message ID or a piece of evidence. Omit the field for proactive actions with no triggering event."
)

func TraceRoleTool(tool string) bool {
	switch tool {
	case "route_trigger_messages", "ignore_trigger_messages", "create_ticket", "send_to_ticket", "supplement_ticket", "block_ticket", "complete_ticket", "cancel_ticket", "reopen_ticket", "reply_issue", "retitle_issue", "update_issue_summary", "update_issue_block", "complete_issue", "cancel_issue", "reopen_issue":
		return true
	default:
		return false
	}
}
