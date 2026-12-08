package core

import (
	"encoding/json"
	"mime"
	"net/url"
	"strconv"
	"strings"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

const (
	markdownHeaderStart = "\n\n```json\n"
	markdownHeaderEnd   = "\n```\n"
)

type markdownInputBatch struct {
	title, runtimeType string
	header             markdownInputHeader
	sections           strings.Builder
	attachments        []events.ContentBlock
	size               int
}

type markdownInputHeader struct {
	Issue  json.RawMessage   `json:"issue,omitempty"`
	Ticket json.RawMessage   `json:"ticket,omitempty"`
	Events []json.RawMessage `json:"events"`
}

type markdownEvent struct {
	issue       json.RawMessage
	ticket      json.RawMessage
	json        json.RawMessage
	section     string
	attachments []events.ContentBlock
	size        int
}

type markdownAttachment struct {
	Index         int    `json:"inputIndex"`
	Type          string `json:"type"`
	MaterialIndex int    `json:"materialIndex,omitempty"`
}

func newMarkdownInputBatch(binding SessionBinding) *markdownInputBatch {
	title := "# Router Session 输入"
	switch binding.Role {
	case "issue":
		title = "# Issue Session 输入"
	case "ticket":
		title = "# Ticket Session 输入"
	}
	return &markdownInputBatch{
		title: title, runtimeType: binding.RuntimeType,
		size: len(title) + len(markdownHeaderStart) + len(`{"events":[]}`) + len(markdownHeaderEnd),
	}
}

func (batch *markdownInputBatch) appendEvent(view, minimal internalEvent) (added, enriched bool, err error) {
	candidate, err := batch.renderEvent(view)
	if err != nil {
		return false, false, err
	}
	if !batch.fits(candidate) && len(view.messageContent) != 0 {
		view.messageContent = nil
		candidate, err = batch.renderEvent(view)
		if err != nil {
			return false, false, err
		}
	}
	enriched = batch.fits(candidate)
	if !enriched {
		minimal.replyInstruction, minimal.quotedReply = view.replyInstruction, view.quotedReply
		minimal.threadID, minimal.routing = view.threadID, view.routing
		minimal.truncated = minimal.truncated || view.report != nil
		candidate, err = batch.renderEvent(minimal)
		if err != nil {
			return false, false, err
		}
		if !batch.fits(candidate) {
			return false, false, nil
		}
	}
	if len(candidate.issue) != 0 {
		batch.header.Issue = candidate.issue
	}
	if len(candidate.ticket) != 0 {
		batch.header.Ticket = candidate.ticket
	}
	batch.header.Events = append(batch.header.Events, candidate.json)
	batch.sections.WriteString(candidate.section)
	batch.attachments = append(batch.attachments, candidate.attachments...)
	batch.size += candidate.size
	return true, enriched, nil
}

func (batch *markdownInputBatch) fits(candidate markdownEvent) bool {
	return candidate.size <= previewBytes && batch.size+candidate.size <= batchBytes
}

func (batch *markdownInputBatch) renderEvent(view internalEvent) (markdownEvent, error) {
	var candidate markdownEvent
	var err error
	if view.issue != nil && len(batch.header.Issue) == 0 {
		candidate.issue, err = json.Marshal(issuePromptFields(view.issue))
		if err != nil {
			return candidate, err
		}
		candidate.size += len(`"issue":,`) + len(candidate.issue)
	}
	if view.ticket != nil && (view.Kind == ticketSessionStarted || view.Kind == ticketSessionUpdateKind) {
		if len(batch.header.Ticket) == 0 {
			candidate.ticket, err = view.ticket.MarshalAgentPromptJSON()
			if err != nil {
				return candidate, err
			}
			candidate.size += len(`"ticket":,`) + len(candidate.ticket)
		}
		view.ticket = nil
	}
	contents, needsReplyCheck := view.messageContent, view.replyInstruction != ""
	view.issue, view.replyInstruction, view.messageContent = nil, "", nil
	if view.Kind == routedMessageKind {
		view.ticket = nil
	}
	fields, err := view.agentPromptFields()
	if err != nil {
		return candidate, err
	}
	if needsReplyCheck {
		fields["checkReplyRequired"] = true
	}
	var body strings.Builder
	var attachments []markdownAttachment
	var inlineMaterials []int
	for _, content := range contents {
		var message strings.Builder
		for _, block := range content.Blocks {
			if writeMarkdownBlock(&message, block) {
				continue
			}
			kind := nativePromptBlockType(batch.runtimeType, block)
			if kind == "" {
				continue
			}
			raw, err := json.Marshal(block)
			if err != nil {
				return candidate, err
			}
			candidate.size += 1 + len(raw)
			candidate.attachments = append(candidate.attachments, block)
			attachments = append(attachments, markdownAttachment{
				Index:         len(batch.attachments) + len(candidate.attachments),
				Type:          kind,
				MaterialIndex: content.MaterialIndex,
			})
		}
		if message.Len() != 0 {
			if content.MaterialIndex != 0 {
				inlineMaterials = append(inlineMaterials, content.MaterialIndex)
				if body.Len() != 0 {
					body.WriteByte('\n')
				}
				body.WriteString("### 材料 " + strconv.Itoa(content.MaterialIndex) + "\n\n")
			}
			if content.Source != "" {
				writePromptQuote(&body, "来源 · "+content.Source)
				body.WriteString(">\n")
			}
			body.WriteString(message.String())
		}
	}
	if body.Len() != 0 {
		fields["inline"] = true
		candidate.section = "\n## 消息 " + strconv.Itoa(len(batch.header.Events)+1) + "\n\n" + body.String()
	}
	if len(attachments) != 0 {
		fields["attachments"] = attachments
	}
	if len(inlineMaterials) != 0 {
		fields["inlineMaterials"] = inlineMaterials
	}
	candidate.json, err = json.Marshal(fields)
	candidate.size += len(candidate.json) + len(candidate.section)
	if len(batch.header.Events) != 0 {
		candidate.size++
	}
	return candidate, err
}

func (batch *markdownInputBatch) input() (runtime.Input, error) {
	header, err := json.Marshal(batch.header)
	if err != nil {
		return runtime.Input{}, err
	}
	text := batch.title + markdownHeaderStart + string(header) + markdownHeaderEnd + batch.sections.String()
	return runtime.Input{Content: append([]events.ContentBlock{events.Text(text)}, batch.attachments...)}, nil
}

func writePromptQuote(output *strings.Builder, text string) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	for line := range strings.SplitSeq(text, "\n") {
		if line == "" {
			output.WriteString(">\n")
			continue
		}
		output.WriteString("> ")
		output.WriteString(line)
		output.WriteByte('\n')
	}
}

func writeMarkdownBlock(output *strings.Builder, block events.ContentBlock) bool {
	switch {
	case block.Text != nil:
		writePromptQuote(output, block.Text.Text)
		return true
	case block.ResourceLink != nil:
		link := block.ResourceLink
		if link.MIMEType != nil {
			media, _, err := mime.ParseMediaType(*link.MIMEType)
			if err != nil || media != "text/html" {
				return false
			}
		}
		if parsed := webLink(link.URI); parsed != nil {
			target := strings.NewReplacer("<", "%3C", ">", "%3E", "\\", "%5C").Replace(parsed.String())
			writePromptQuote(output, "<"+target+">")
		} else {
			writePromptQuote(output, link.URI)
		}
		return true
	default:
		return false
	}
}

func webLink(value string) *url.URL {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil
	}
	return parsed
}

func nativePromptBlockType(runtimeType string, block events.ContentBlock) string {
	switch {
	case block.Image != nil && block.Image.Annotations == nil:
		if supportsPromptImage(runtimeType, block.Image.MIMEType) {
			return "image"
		}
	case block.Audio != nil && block.Audio.Annotations == nil:
		if runtimeType == "codex" && codexPromptMedia(block.Audio.MIMEType, "audio/") {
			return "audio"
		}
	case block.EmbeddedResource != nil && block.EmbeddedResource.Annotations == nil:
		resource := block.EmbeddedResource.Resource
		if runtimeType == "claude" && (resource.Text != nil && (resource.MIMEType == nil || *resource.MIMEType == "text/plain") ||
			resource.Blob != nil && resource.MIMEType != nil && *resource.MIMEType == "application/pdf") {
			return "resource"
		}
	case block.ResourceLink != nil && block.ResourceLink.Annotations == nil:
		link := block.ResourceLink
		if link.MIMEType != nil && webLink(link.URI) != nil &&
			(supportsPromptImage(runtimeType, *link.MIMEType) || runtimeType == "claude" && *link.MIMEType == "application/pdf") {
			return "resource_link"
		}
	}
	return ""
}

func supportsPromptImage(runtimeType, mimeType string) bool {
	switch runtimeType {
	case "codex":
		return codexPromptMedia(mimeType, "image/")
	case "claude":
		switch mimeType {
		case "image/jpeg", "image/png", "image/gif", "image/webp":
			return true
		}
	}
	return false
}

func codexPromptMedia(mimeType, prefix string) bool {
	media, params, err := mime.ParseMediaType(mimeType)
	subtype, matches := strings.CutPrefix(media, prefix)
	return err == nil && len(params) == 0 && matches && subtype != "*" && url.PathEscape(subtype) == subtype
}
