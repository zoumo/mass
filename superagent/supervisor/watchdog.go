package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/zoumo/mass/internal/childproc"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/watchdog"
)

var errCoreConnectionUnavailable = errors.New("Core connection unavailable")

type WatchdogStatus struct {
	CoreStatus
	Enabled     bool             `json:"enabled"`
	Observation *watchdog.Status `json:"observation,omitempty"`
}

func (s *service) watchdogSnapshot() WatchdogStatus {
	return WatchdogStatus{CoreStatus: s.watchdog.snapshot(), Enabled: s.intent.Watchdog.Enabled}
}

func (s *service) prepareWatchdog(ctx context.Context, core *coreRoute, coreGeneration, generation, token string) (childproc.Spec, error) {
	if s.config.PrepareWatchdog == nil || s.config.WatchdogEvidenceToken == "" {
		return childproc.Spec{}, errConfigurationUnavailable
	}
	var mass corehttp.WatchdogMASS
	if err := core.watchdogRequest(ctx, http.MethodGet, corehttp.WatchdogMASSPath, coreGeneration, s.config.CoreConfigToken, &mass); err != nil {
		return childproc.Spec{}, errCoreConnectionUnavailable
	}
	return s.config.PrepareWatchdog(ctx, mass, s.origin, generation, token)
}

func (s *service) checkWatchdog(w http.ResponseWriter, request *http.Request) {
	path, limit := watchdog.CheckPath, watchdog.DefaultTimeout
	if raw := request.URL.Query().Get("timeout"); raw != "" {
		var err error
		limit, err = time.ParseDuration(raw)
		if err != nil || limit <= 0 || limit > watchdog.DefaultTimeout {
			writeConfigProblem(w, model.Problem("invalid_argument", "Watchdog timeout must be positive and at most 2m"))
			return
		}
		path += "?" + (url.Values{"timeout": {limit.String()}}).Encode()
	}
	s.mu.Lock()
	route, generation := s.watchdog.route, s.watchdog.status.Generation
	s.mu.Unlock()
	if route == nil {
		writeConfigProblem(w, model.Problem("unavailable", "Watchdog is not ready"))
		return
	}
	ctx, cancel := context.WithTimeout(request.Context(), limit+watchdog.ShutdownTimeout)
	defer cancel()
	var result watchdog.Result
	if err := route.watchdogRequest(ctx, http.MethodPost, path, generation, route.token, &result); err != nil {
		writeConfigProblem(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (route *coreRoute) watchdogRequest(ctx context.Context, method, path, generation, token string, output any) error {
	if !route.active() {
		return model.Problem("unavailable", "component generation is not ready")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(route.ctx, cancel)()
	request, err := http.NewRequestWithContext(ctx, method, route.target+path, http.NoBody)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set(corehttp.GenerationHeader, generation)
	response, err := route.transport.RoundTrip(request)
	if err != nil {
		return model.Problem("unavailable", "component request could not be confirmed")
	}
	defer response.Body.Close()
	if response.Header.Get(corehttp.GenerationHeader) != generation || !route.active() {
		return model.Problem("unavailable", "component generation changed")
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, corehttp.MaxConfigBytes+1))
	if response.StatusCode != http.StatusOK {
		var envelope struct {
			Error *model.Error `json:"error"`
		}
		if decoder.Decode(&envelope) == nil && envelope.Error != nil {
			return envelope.Error
		}
		return model.Problem("unavailable", "unexpected component response")
	}
	if decoder.Decode(output) != nil || decoder.Decode(new(any)) != io.EOF || !route.active() {
		return model.Problem("unavailable", "component response could not be confirmed")
	}
	return nil
}
