// Package http owns Core HTTP adapter contracts and wire projections.
package http

import "time"

type ComponentStatus struct {
	Status     string     `json:"status" enum:"ready,starting,degraded,unavailable,disabled,not_managed"`
	ObservedAt *time.Time `json:"observedAt,omitempty"`
}

type TriggerStatuses struct {
	GitHub ComponentStatus `json:"github"`
	DWS    ComponentStatus `json:"dws"`
}

type WatchdogSnapshot struct {
	Enabled bool           `json:"enabled"`
	Running bool           `json:"running"`
	Latest  *WatchdogCheck `json:"latest,omitempty"`
}

type WatchdogCheck struct {
	ReleaseUnconfirmed bool      `json:"releaseUnconfirmed,omitempty"`
	ObservedAt         time.Time `json:"observedAt"`
	Status             string    `json:"status" enum:"finding,no_finding,incomplete"`
	Reason             string    `json:"reason"`
	IssueID            string    `json:"issueId,omitempty"`
	TicketID           string    `json:"ticketId,omitempty"`
	Judgment           string    `json:"judgment,omitempty"`
	Recommendation     string    `json:"recommendation,omitempty"`
}
