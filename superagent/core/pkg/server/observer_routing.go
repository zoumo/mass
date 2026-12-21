package server

import "github.com/zoumo/mass/superagent/core/pkg/routing"

// A batch receipt is stored on its first request. Match this Message's latest
// request in the receipt so a prior decision cannot explain a later return.
const observerRouting = `CASE WHEN trigger_messages.routing_state IS NOT NULL THEN json_patch(
 ` + routing.AgentRoutingProjection + `,
 json_object(
  'ignoreReason',CASE WHEN trigger_messages.routing_state='ignored' THEN (
   SELECT decision.route_result->>'$.reason'
   FROM internal_events decision, json_each(decision.route_result,'$.requestEventIds') request
   WHERE decision.route_key IS NOT NULL AND decision.route_result->>'$.kind'='ignore'
   AND request.key=trigger_messages.id AND request.value=(
    SELECT d.event_id FROM routing_events d
    WHERE d.message_id=trigger_messages.id AND d.kind='route_request'
    ORDER BY d.seq DESC LIMIT 1
   )
  ) END,
  'origin',CASE WHEN trigger_messages.routing_state='routed' THEN (
   SELECT json_extract(d.sender,'$.kind') FROM routing_events d
   WHERE d.message_id=trigger_messages.id AND ` + routing.ActiveRoutePredicate + `
   ORDER BY d.seq DESC LIMIT 1
  ) END,
  'requestStatus',CASE WHEN trigger_messages.routing_state='pending' THEN (
   SELECT d.status FROM routing_events d
   WHERE d.message_id=trigger_messages.id AND d.kind='route_request'
   ORDER BY d.seq DESC LIMIT 1
  ) END
 )) END`
