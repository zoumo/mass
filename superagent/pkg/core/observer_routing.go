package core

const observerRouting = `CASE WHEN trigger_messages.routing_state IS NOT NULL THEN json_patch(
 json_object('round',` + routingRound + `,'state',trigger_messages.routing_state),
 json_object(
  'origin',CASE WHEN trigger_messages.routing_state='routed' THEN (
   SELECT json_extract(d.sender,'$.kind') FROM routing_events d
   WHERE d.message_id=trigger_messages.id AND ` + activeRoute + `
   ORDER BY d.seq DESC LIMIT 1
  ) END,
  'requestStatus',CASE WHEN trigger_messages.routing_state='pending' THEN (
   SELECT d.status FROM routing_events d
   WHERE d.message_id=trigger_messages.id AND d.kind='route_request'
   ORDER BY d.seq DESC LIMIT 1
  ) END
 )) END`
