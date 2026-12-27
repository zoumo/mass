package server

import (
	"context"
	"net/http"
	"reflect"
	"time"

	"github.com/danielgtaylor/huma/v2"

	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

const watchdogReadPath = coreResourcePrefix + "watchdog"

// WatchdogCheckPath starts one check against Core's embedded MASS.
const WatchdogCheckPath = watchdogReadPath + "/check"

func (s *Server) registerWatchdog(api *httpAPI) {
	if s.config.watchdogEvidenceToken != "" {
		api.router.Get(sessionpkg.WatchdogEvidencePath, func(w http.ResponseWriter, request *http.Request) {
			if !api.admit(w, request) {
				return
			}
			defer func() { <-api.inFlight }()
			s.watchdogEvidenceHTTP(w, request)
		})
	}
	registerJSONRead(s, api, huma.Operation{
		Path: watchdogReadPath, OperationID: "getWatchdog", Tags: []string{"Core"},
		Summary:   "Read the latest scheduled Watchdog check",
		Responses: api.readResponses(api.schema(reflect.TypeFor[corehttp.WatchdogSnapshot]()), false),
	}, func(_ context.Context, _ *struct{}, _ bool) (corehttp.WatchdogSnapshot, error) {
		s.watchdogMu.RLock()
		defer s.watchdogMu.RUnlock()
		return s.watchdogStatus, nil
	})
	api.registerRaw(huma.Operation{
		Method: http.MethodPost, Path: WatchdogCheckPath,
		OperationID: "runWatchdogCheck", Tags: []string{"Operator"},
		Summary:    "Run a Watchdog check through Core embedded MASS",
		Security:   bearerSecurity(operatorBearer),
		Parameters: []*huma.Param{queryString("timeout", "Positive Go duration for the check. Defaults to 2m.")},
		Responses: map[string]*huma.Response{
			"200": jsonResponse("Completed check, including incomplete results", api.schema(reflect.TypeFor[sessionpkg.WatchdogResult]())),
			"400": api.coreError("Invalid timeout"),
			"401": api.coreError("Operator credential required"),
			"403": api.coreError("Operator request forbidden"),
			"409": api.coreError("Core is configured for external MASS"),
		},
	}, s.observeResourceHTTP(http.HandlerFunc(s.postWatchdogCheck)).ServeHTTP)
}

func (s *Server) postWatchdogCheck(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeOperator(w, r) {
		return
	}
	if s.embeddedMassd == nil {
		s.fail(w, model.Problem("conflict", "Watchdog requires Core embedded MASS"))
		return
	}
	timeout := WatchdogDefaultTimeout
	if raw := r.URL.Query().Get("timeout"); raw != "" {
		var err error
		timeout, err = time.ParseDuration(raw)
		if err != nil || timeout <= 0 {
			s.fail(w, model.Problem("invalid_argument", "watchdog timeout must be a positive duration"))
			return
		}
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	unregister := context.AfterFunc(s.observerLife, cancel) //nolint:contextcheck // watchdog work is server-scoped
	defer unregister()
	s.write(w, http.StatusOK, s.runWatchdog(ctx, timeout))
}
