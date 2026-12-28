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
