package server

import (
	"context"
	"encoding/json"
	"time"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

type ticketSessionObservation struct {
	SessionBindingID string `json:"sessionBindingId"`
	State            string `json:"state"`
	ObservedAt       string `json:"observedAt,omitempty"`
	ObservationGap   string `json:"observationGap,omitempty"`
}

func (s *Server) observeTicket(ctx context.Context, raw json.RawMessage) json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return raw
	}
	var sessionBindingID string
	if json.Unmarshal(fields["currentSessionBindingId"], &sessionBindingID) != nil || sessionBindingID == "" {
		return raw
	}
	state, err := json.Marshal(s.observeTicketSession(ctx, sessionBindingID))
	if err != nil {
		return raw
	}
	fields["ticketSession"] = state
	data, err := json.Marshal(fields)
	if err != nil {
		return raw
	}
	return data
}

func (s *Server) observeTicketSession(ctx context.Context, sessionBindingID string) ticketSessionObservation {
	observation := ticketSessionObservation{SessionBindingID: sessionBindingID, State: "unknown", ObservationGap: "ticket_session_unavailable"}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	b, err := s.store.readyTicketBinding(ctx, sessionBindingID)
	if err != nil || b.SessionID == "" || b.SessionUID == "" {
		return observation
	}
	c, err := s.massClient()
	if err != nil {
		return observation
	}
	defer func() { _ = c.Close() }()
	var session resource.Session
	if err := c.GetSession(ctx, resource.SessionRef{SessionID: b.SessionID}, &session); err != nil {
		return observation
	}
	if session.Metadata.UID != b.SessionUID || session.Status.SessionID != b.SessionID ||
		session.Metadata.Namespace != b.Namespace || session.Metadata.Name != b.Name {
		observation.ObservationGap = "ticket_session_identity_mismatch"
		return observation
	}
	if session.Status.State != "" {
		observation.State, observation.ObservedAt, observation.ObservationGap = string(session.Status.State), model.Now(), ""
		if observation.State == "unknown" {
			observation.ObservationGap = "massd_session_state_unknown"
		}
	}
	return observation
}
