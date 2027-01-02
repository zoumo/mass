package agentrelay

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

// Interactions remembers the kind of each live request on one SDK Session.
// The SDK owns native answer authority and settlement.
type Interactions struct {
	mu      sync.Mutex
	pending map[agent.InteractionRef]*interaction
}

type interaction struct {
	kind      agent.InteractionKind
	eventID   string
	observed  bool
	answering bool
}

func (p *Interactions) Answer(ctx context.Context, session agent.Session, ref agent.InteractionRef, value any, mapNativeError func(error) error) (runtime.Acceptance, error) {
	notSent := runtime.Acceptance{Sent: runtime.Bool(false)}
	p.mu.Lock()
	entry := p.pending[ref]
	if entry == nil {
		var err error
		entry, err = pendingInteraction(session, ref)
		if err != nil {
			p.mu.Unlock()
			return notSent, mapNativeError(err)
		}
		if entry != nil {
			// Hold the relay lock across the snapshot and insert so a close
			// cannot be observed between them and leave a stale entry behind.
			p.remember(ref, entry)
		}
	}
	if entry == nil || entry.answering {
		p.mu.Unlock()
		return notSent, runtime.FailedPrecondition("interaction is no longer answerable")
	}
	kind := entry.kind
	p.mu.Unlock()

	answer, err := parseAnswer(kind, value)
	if err != nil {
		return notSent, err
	}

	p.mu.Lock()
	if p.pending[ref] != entry || entry.answering {
		p.mu.Unlock()
		return notSent, runtime.FailedPrecondition("interaction is no longer answerable")
	}
	entry.answering = true
	p.mu.Unlock()

	receipt, err := session.Answer(ctx, ref, answer)
	receipt.Acceptance = answerDispatchEvidence(receipt.Acceptance, err)
	if err != nil && receipt.Acceptance.Sent != nil && !*receipt.Acceptance.Sent && agent.CodeOf(err) != agent.ErrorOutcomeUnknown {
		p.mu.Lock()
		if p.pending[ref] == entry {
			entry.answering = false
		}
		p.mu.Unlock()
	}
	return MapAcceptance(receipt.Acceptance), mapNativeError(err)
}

func pendingInteraction(session agent.Session, ref agent.InteractionRef) (*interaction, error) {
	reader, ok := session.(agent.PendingInteractionReader)
	if !ok {
		return nil, nil
	}
	pending, err := reader.PendingInteractions()
	if agent.CodeOf(err) == agent.ErrorUnsupported {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for _, event := range pending {
		if request, ok := event.Payload.(agent.InteractionRequestedPayload); ok && request.Interaction == ref {
			return &interaction{kind: request.Request.Kind, eventID: event.EventID}, nil
		}
	}
	return nil, nil
}

func (p *Interactions) remember(ref agent.InteractionRef, entry *interaction) {
	if p.pending == nil {
		p.pending = make(map[agent.InteractionRef]*interaction)
	}
	p.pending[ref] = entry
}

func parseAnswer(kind agent.InteractionKind, value any) (agent.Answer, error) {
	fields, ok := value.(map[string]any)
	if !ok || fields == nil {
		return nil, runtime.InvalidArgument("interaction requires an object answer")
	}
	var answer agent.Answer
	switch kind {
	case agent.InteractionPermission:
		for key := range fields {
			if key != "outcome" && key != "optionId" {
				return nil, runtime.InvalidArgument("permission answer contains unsupported fields")
			}
		}
		outcome, _ := fields["outcome"].(string)
		option, _ := fields["optionId"].(string)
		if _, exists := fields["optionId"]; exists && option == "" {
			return nil, runtime.InvalidArgument("permission optionId must be a nonempty string")
		}
		answer = agent.PermissionAnswer{Outcome: agent.PermissionOutcome(outcome), OptionID: option}
	case agent.InteractionForm:
		for key := range fields {
			if key != "action" && key != "content" {
				return nil, runtime.InvalidArgument("form answer contains unsupported fields")
			}
		}
		action, _ := fields["action"].(string)
		var content map[string]any
		if raw, exists := fields["content"]; exists {
			if action != string(agent.FormAccept) {
				return nil, runtime.InvalidArgument("declined or canceled form answer must not contain content")
			}
			var valid bool
			content, valid = raw.(map[string]any)
			if !valid || content == nil {
				return nil, runtime.InvalidArgument("form content must be a JSON object")
			}
			if _, err := json.Marshal(content); err != nil {
				return nil, runtime.InvalidArgument("form content must be JSON-compatible")
			}
		}
		answer = agent.FormAnswer{Outcome: agent.FormOutcome(action), Content: content}
	case agent.InteractionURL:
		action, _ := fields["action"].(string)
		if len(fields) != 1 || action == "" {
			return nil, runtime.InvalidArgument("URL answer requires only action")
		}
		answer = agent.URLAnswer{Outcome: agent.URLOutcome(action)}
	default:
		return nil, runtime.InvalidArgument("unsupported interaction kind")
	}
	if err := agent.ValidateAnswer(kind, answer); err != nil {
		return nil, MapError(err)
	}
	return answer, nil
}

func (p *Interactions) observe(event events.SessionEvent) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch payload := event.Payload().(type) {
	case events.InteractionRequested:
		if entry := p.pending[payload.Interaction]; entry != nil {
			if entry.observed || entry.eventID != event.EventID || entry.kind != payload.Request.Kind {
				return errors.New("SDK reused a live interaction reference")
			}
			entry.observed = true
		} else {
			p.remember(payload.Interaction, &interaction{kind: payload.Request.Kind, observed: true})
		}
	case events.InteractionClosed:
		delete(p.pending, payload.Interaction)
	}
	return nil
}
