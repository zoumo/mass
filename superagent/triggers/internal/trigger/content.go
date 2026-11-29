package trigger

import (
	"time"

	"github.com/zoumo/mass/massd/pkg/events"
)

// SourceText puts the source facts that the agent needs in one text block.
func SourceText(text, actor string, at time.Time) events.ContentBlock {
	if actor != "" {
		text += "\n\nAuthor: " + actor
	}
	if !at.IsZero() {
		text += "\n\nSource time: " + at.UTC().Format(time.RFC3339Nano)
	}
	return events.Text(text)
}

// WebLink keeps the original URI and leaves the MIME type unset.
func WebLink(uri string) events.ContentBlock {
	return events.ContentBlock{ResourceLink: &events.ContentBlockResourceLink{URI: uri, Name: "URL"}}
}
