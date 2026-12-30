package service

import (
	"context"
	"errors"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func (s *Service) ListRuntimeModels(ctx context.Context, name string, refresh bool) (result resource.RuntimeModelCatalog, resultErr error) {
	ctx, span := s.telemetry.start(ctx, "mass.runtime.list_models")
	defer func() { finishOperation(span, resultErr, string(result.Status)) }()
	if err := ctx.Err(); err != nil {
		return resource.RuntimeModelCatalog{}, err
	}
	_, run, err := s.startRuntime(ctx, name)
	if err != nil {
		return resource.RuntimeModelCatalog{}, err
	}
	span.SetAttributes(providerAttribute(run.provider))
	run.admission.RLock()
	defer run.admission.RUnlock()
	s.mu.Lock()
	active := s.runs[name] == run && run.started && !run.stopping && !s.closing
	s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return resource.RuntimeModelCatalog{}, err
	}
	if !active {
		return resource.RuntimeModelCatalog{}, runtime.FailedPrecondition("runtime not running")
	}
	return listBoundRuntimeModels(ctx, run, refresh)
}

func listBoundRuntimeModels(ctx context.Context, run *runBinding, refresh bool) (resource.RuntimeModelCatalog, error) {
	lister, ok := run.core.(agent.ModelLister)
	if !ok {
		return resource.RuntimeModelCatalog{Status: resource.RuntimeModelsUnsupported}, nil
	}
	catalog, err := lister.ListModels(ctx, agent.ListModelsOptions{Refresh: refresh})
	if canceled := ctx.Err(); canceled != nil {
		return resource.RuntimeModelCatalog{}, canceled
	}
	if err == nil {
		models := catalog.Models
		if models == nil {
			models = []agent.Model{}
		}
		return resource.RuntimeModelCatalog{Status: resource.RuntimeModelsAvailable, Models: models}, nil
	}
	if operation, ok := errors.AsType[*runtime.OperationError](err); ok {
		switch {
		case operation.Code == string(agent.ErrorUnsupported) && operation.Reason == agent.ErrorReasonListModelsUnsupported:
			return resource.RuntimeModelCatalog{Status: resource.RuntimeModelsUnsupported}, nil
		case operation.Code == string(agent.ErrorUnavailable) && operation.Reason == agent.ErrorReasonListModelsUnavailable:
			return resource.RuntimeModelCatalog{Status: resource.RuntimeModelsUnavailable}, nil
		}
	}
	return resource.RuntimeModelCatalog{}, err
}
