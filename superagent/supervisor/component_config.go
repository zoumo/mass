package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/zoumo/mass/internal/childproc"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/watchdog"
)

func WithStoppedDeployment(dir string, run func() error) (result error) {
	state, lock, err := openState(dir, false, nil, false, false)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, lock.Close()) }()
	if state.Running || state.Unsettled != "" {
		return model.Problem("conflict", "stop the deployment and confirm Core cleanup before editing offline")
	}
	return run()
}

func WithStoppedTrigger(dir, id string, run func(TriggerSpec) error) (result error) {
	state, lock, err := openState(dir, false, nil, false, false)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, lock.Close()) }()
	trigger, exists := state.Triggers[id]
	if !exists {
		return model.Problem("not_found", "unknown Trigger instance")
	}
	if (state.Running && trigger.Enabled) || trigger.Unsettled != "" {
		return model.Problem("conflict", "disable the Trigger or stop the deployment and confirm Trigger cleanup before editing offline")
	}
	return run(trigger.TriggerSpec)
}

func WithStoppedWatchdog(dir string, run func() error) (result error) {
	state, lock, err := openState(dir, false, nil, false, false)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, lock.Close()) }()
	if state.Watchdog == nil {
		return model.Problem("not_found", "no Watchdog is enrolled")
	}
	if (state.Running && state.Watchdog.Enabled) || state.Watchdog.Unsettled != "" {
		return model.Problem("conflict", "disable Watchdog or stop the deployment and confirm Watchdog cleanup before editing offline")
	}
	return run()
}

func (s *service) manageCoreConfig(w http.ResponseWriter, request *http.Request, apply bool) {
	var update *corehttp.ConfigUpdate
	var selection corehttp.ConfigApply
	var requestID string
	switch {
	case apply && request.Method == http.MethodPost:
		if err := corehttp.DecodeConfigRequest(w, request, &selection); err != nil || selection.ExpectedRevision == nil {
			writeProblem(w, http.StatusBadRequest, model.Problem("invalid_argument", "apply requires expectedRevision"))
			return
		}
		requestID = request.Header.Get("Idempotency-Key")
		if !requestIDPattern.MatchString(requestID) {
			writeProblem(w, http.StatusBadRequest, model.Problem("invalid_argument", "apply requires a valid Idempotency-Key"))
			return
		}
	case !apply && request.Method == http.MethodPut:
		update = new(corehttp.ConfigUpdate)
		if err := corehttp.DecodeConfigRequest(w, request, update); err != nil {
			writeProblem(w, http.StatusBadRequest, model.Problem("invalid_argument", err.Error()))
			return
		}
	case !apply && request.Method == http.MethodGet:
	default:
		if apply {
			w.Header().Set("Allow", http.MethodPost)
		} else {
			w.Header().Set("Allow", "GET, PUT")
		}
		writeProblem(w, http.StatusMethodNotAllowed, model.Problem("invalid_argument", "method not allowed"))
		return
	}
	status, value, err := s.coreConfiguration(request.Context(), update, selection.ExpectedRevision, requestID)
	if err != nil {
		writeConfigProblem(w, err)
		return
	}
	writeJSON(w, status, value)
}

func (s *service) coreConfiguration(ctx context.Context, update *corehttp.ConfigUpdate, apply *uint64, requestID string) (int, any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.fatal != nil || s.config.OfflineCoreConfig == nil {
		return 0, nil, model.Problem("unavailable", "Core configuration is unavailable")
	}
	if apply != nil {
		requestID = "apply:" + requestID
		if revision, exists := s.intent.Restarts[requestID]; exists {
			status := s.snapshot()
			status.OperationRevision = revision
			return http.StatusAccepted, status, nil
		}
	}
	if !s.intent.Running && s.core.State == "stopped" && s.intent.Unsettled == "" {
		if apply != nil {
			return 0, nil, model.Problem("conflict", "start the deployment to apply its saved configuration")
		}
		view, err := s.config.OfflineCoreConfig(s.origin, update)
		return http.StatusOK, view, err
	}
	if s.route == nil || !s.route.active() {
		return 0, nil, model.Problem("unavailable", "wait for Core readiness or stop the deployment to edit offline")
	}
	method := http.MethodGet
	var input any
	switch {
	case update != nil:
		method, input = http.MethodPut, update
	case apply != nil:
		method, input = http.MethodPost, corehttp.ConfigApply{ExpectedRevision: apply}
	}
	view, err := s.route.configuration(ctx, corehttp.ComponentConfigPath, s.config.CoreConfigToken, s.core.Generation, method, input)
	if err != nil || apply == nil {
		return http.StatusOK, view, err
	}
	if view.AppliedRevision == view.SavedRevision {
		return http.StatusOK, s.snapshot(), nil
	}
	status, problem := s.changeLocked("restart", requestID)
	if problem != nil {
		return 0, nil, problem
	}
	return http.StatusAccepted, status, nil
}

func (route *coreRoute) configuration(ctx context.Context, path, token, generation, method string, payload any) (corehttp.ConfigView, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	defer context.AfterFunc(route.ctx, cancel)()
	var input io.Reader = http.NoBody
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return corehttp.ConfigView{}, err
		}
		input = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, route.target+path, input)
	if err != nil {
		return corehttp.ConfigView{}, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set(corehttp.GenerationHeader, generation)
	response, err := route.transport.RoundTrip(request)
	if err != nil {
		return corehttp.ConfigView{}, model.Problem("unavailable", "component configuration request could not be confirmed; read the saved revision before retrying")
	}
	defer response.Body.Close()
	if strings.HasPrefix(path, watchdog.Prefix+"/") && (response.Header.Get(corehttp.GenerationHeader) != generation || !route.active()) {
		return corehttp.ConfigView{}, model.Problem("unavailable", "Watchdog generation changed; read the saved revision before retrying")
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, 6*corehttp.MaxConfigBytes+4096))
	if response.StatusCode != http.StatusOK {
		var envelope struct {
			Error *model.Error `json:"error"`
		}
		if decoder.Decode(&envelope) == nil && envelope.Error != nil {
			return corehttp.ConfigView{}, envelope.Error
		}
		return corehttp.ConfigView{}, model.Problem("unavailable", "unexpected component configuration response")
	}
	var view corehttp.ConfigView
	if err := decoder.Decode(&view); err != nil {
		return corehttp.ConfigView{}, err
	}
	return view, nil
}

func writeConfigProblem(w http.ResponseWriter, err error) {
	var problem *model.Error
	if errors.Is(err, childproc.ErrLockHeld) {
		problem = model.Problem("conflict", "component slot is still owned")
	} else if !errors.As(err, &problem) {
		problem = model.Problem("unavailable", "component configuration operation failed")
	}
	status := http.StatusBadRequest
	switch problem.Code {
	case "conflict", "failed_precondition":
		status = http.StatusConflict
	case "unavailable":
		status = http.StatusServiceUnavailable
	}
	writeProblem(w, status, problem)
}
