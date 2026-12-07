package service

import (
	"context"
	"errors"
	"time"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

const sessionTitleTimeout = 5 * time.Second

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
	lane.configMu.Lock()
	defer lane.configMu.Unlock()
	current, err := s.GetSession(resource.SessionRef{SessionID: session.Status.SessionID})
	if err != nil {
		return err
	}
	if !sameSessionIdentity(session.Metadata, current) || current.Metadata.Annotations[resource.SessionTitleAnnotation] != title {
		return nil
	}
	err = driver.SetSessionTitle(ctx, session.Status.SessionID, title)
	var problem *runtime.OperationError
	if errors.As(err, &problem) && problem.Code == "unsupported" {
		return nil
	}
	return err
}
