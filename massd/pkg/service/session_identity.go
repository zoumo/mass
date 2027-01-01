package service

import (
	"encoding/base64"
	"errors"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

func mapSessionIdentity(item events.StreamItem, session resource.Session) events.StreamItem {
	id := session.Status.SessionID
	if item.Control != nil {
		control := *item.Control
		control.SessionID = id
		if control.ResumedSession != nil {
			resumed := *control.ResumedSession
			resumed.SessionID = id
			control.ResumedSession = &resumed
		}
		item.Control = &control
		return item
	}
	event := &item.Event
	event.Agent = &events.AgentOrigin{RuntimeName: session.Spec.RuntimeRef, SessionID: event.SessionID}
	if event.ItemID != "" {
		event.ItemID = nativeItemKey(event.SessionID, event.ItemID)
	}
	event.SessionID = id
	return item
}

func nativeItemKey(nativeID, itemID string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(nativeID)) + "." +
		base64.RawURLEncoding.EncodeToString([]byte(itemID))
}

// ResolveSession maps an HTTP name-or-ID target to a fixed, exclusive ID
// reference. Operations never repeat name resolution after this boundary.
func (s *Service) ResolveSession(namespace, nameOrID string) (resource.SessionRef, error) {
	if err := resource.ValidateSessionID(nameOrID); err != nil {
		return resource.SessionRef{}, err
	}
	if !validNamespace(namespace) {
		return resource.SessionRef{}, runtime.InvalidArgument("invalid namespace")
	}
	byName, nameErr := s.meta.GetSession(resource.SessionRef{Namespace: namespace, Name: nameOrID})
	if nameErr != nil && !errors.Is(nameErr, store.ErrNotFound) {
		return resource.SessionRef{}, nameErr
	}
	byID, idErr := s.meta.GetSession(resource.SessionRef{SessionID: nameOrID})
	if idErr != nil && !errors.Is(idErr, store.ErrNotFound) {
		return resource.SessionRef{}, idErr
	}
	nameMatch := nameErr == nil && !byName.Recovery.ImportPending
	idMatch := idErr == nil && byID.Metadata.Namespace == namespace && !byID.Recovery.ImportPending
	if nameMatch && idMatch && byName.Status.SessionID != byID.Status.SessionID {
		return resource.SessionRef{}, store.ErrConflict
	}
	if nameMatch {
		if err := resource.ValidateSessionID(byName.Status.SessionID); err != nil {
			return resource.SessionRef{}, err
		}
		return resource.SessionRef{SessionID: byName.Status.SessionID}, nil
	}
	if idMatch {
		return resource.SessionRef{SessionID: byID.Status.SessionID}, nil
	}
	return resource.SessionRef{}, store.ErrNotFound
}
