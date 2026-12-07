package service

import (
	"context"
	"errors"
	"maps"
	"time"
	"unicode/utf8"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

const sessionTitleTimeout = 5 * time.Second

func (s *Service) PatchAnnotations(ctx context.Context, ref resource.SessionRef, patch map[string]*string) (resource.Session, error) {
	if err := ctx.Err(); err != nil {
		return resource.Session{}, err
	}
	for key, value := range patch {
		if !utf8.ValidString(key) {
			return resource.Session{}, runtime.InvalidArgument("Session annotation keys must be valid UTF-8")
		}
		if value != nil {
			if err := resource.ValidateSessionAnnotation(key, *value); err != nil {
				return resource.Session{}, err
			}
		}
	}
	current, err := s.GetSession(ref)
	if err != nil {
		return current, err
	}
	sessionID := current.Status.SessionID
	unlock, err := s.sessionOperation(sessionID)
	if err != nil {
		return current, err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return current, err
	}
	var title string
	updated, err := s.updateSession(resource.SessionRef{SessionID: sessionID}, func(session *resource.Session) bool {
		title = ""
		previous := session.Metadata.Annotations
		next := make(map[string]string, len(previous))
		maps.Copy(next, previous)
		for key, value := range patch {
			if value == nil {
				delete(next, key)
			} else {
				next[key] = *value
			}
		}
		if maps.Equal(previous, next) {
			return false
		}
		if next[resource.SessionTitleAnnotation] != previous[resource.SessionTitleAnnotation] {
			title = next[resource.SessionTitleAnnotation]
		}
		session.Metadata.Annotations = next
		return true
	})
	if err != nil || title == "" {
		return updated, err
	}
	titleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionTitleTimeout)
	defer cancel()
	return updated, s.trySetSessionTitle(titleCtx, updated, title, nil)
}

func (s *Service) trySetSessionTitle(ctx context.Context, session resource.Session, title string, expectedRun *runBinding) error {
	options := sessionWorkOptions{rearmIdle: true, allowObservedUnknown: true}
	run, lane, err := s.controlWork(ctx, session, options)
	if err != nil {
		var problem *runtime.OperationError
		if errors.Is(err, runtime.ErrFailedPrecondition) || errors.As(err, &problem) && problem.Code == "resource_exhausted" {
			return nil
		}
		return err
	}
	defer s.settleWork(ctx, run, lane, options, nil)
	if expectedRun != nil && expectedRun != run {
		return nil
	}
	driver, ok := run.driver.(runtime.SessionTitleDriver)
	if !ok {
		return nil
	}
	err = driver.SetSessionTitle(ctx, session.Status.SessionID, title)
	var problem *runtime.OperationError
	if errors.As(err, &problem) && problem.Code == "unsupported" {
		return nil
	}
	return err
}
