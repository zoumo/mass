package core

type Report struct {
	ID               string   `json:"id"`
	IssueID          string   `json:"issueId"`
	TicketID         string   `json:"ticketId"`
	SessionBindingID string   `json:"sessionBindingId"`
	Revision         int      `json:"goalRevision,omitempty"`
	Kind             string   `json:"kind"`
	Summary          string   `json:"summary"`
	Details          string   `json:"details,omitempty"`
	Evidence         []string `json:"evidence,omitempty"`
	Questions        []string `json:"questions,omitempty"`
	CreatedAt        string   `json:"createdAt"`
	EventID          string   `json:"eventId"`
	Historical       bool     `json:"historical"`
	Current          bool     `json:"-"`
}
