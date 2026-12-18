package events

import "github.com/google/uuid"

// Source is execution-only association. It never enters event JSON/history.
type Source struct{ run string }

func NewSource() Source                    { return Source{run: uuid.NewString()} }
func (s Source) SameRun(other Source) bool { return s.run != "" && s.run == other.run }
