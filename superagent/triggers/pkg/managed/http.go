package managed

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

const ConfigPath = "/internal/supervisor/trigger/config"

type Control struct {
	Generation  string
	Token       string
	Config      *Configuration
	Revision    uint64
	CheckParent func() error
}

func (control *Control) Publish(output io.Writer, endpoint, status string) error {
	return json.NewEncoder(output).Encode(map[string]string{
		"endpoint": endpoint, "status": status, "generation": control.Generation,
	})
}

func (control *Control) Handler(status http.Handler, ready func() bool) http.Handler {
	if control == nil {
		return status
	}
	expected := sha256.Sum256([]byte(control.Token))
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set(corehttp.GenerationHeader, control.Generation)
		token, ok := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
		provided := sha256.Sum256([]byte(token))
		if !ok || subtle.ConstantTimeCompare(provided[:], expected[:]) != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if request.Header.Get(corehttp.GenerationHeader) != control.Generation {
			w.WriteHeader(http.StatusConflict)
			return
		}
		if control.CheckParent() != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if request.URL.Path == "/readyz" {
			if request.Method != http.MethodGet {
				w.Header().Set("Allow", "GET")
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			if !ready() || control.Config.Finish(control.Revision, "") != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		if request.URL.Path != ConfigPath {
			status.ServeHTTP(w, request)
			return
		}
		control.configure(w, request)
	})
}

func (control *Control) Server(status http.Handler, ready func() bool) (*http.Server, func(context.Context) error) {
	server := &http.Server{ReadHeaderTimeout: 3 * time.Second, Handler: control.Handler(status, ready)}
	if control == nil {
		return server, func(context.Context) error { return server.Close() }
	}
	server.ReadTimeout = 5 * time.Second
	server.WriteTimeout = 5 * time.Second
	return server, server.Shutdown
}

func (control *Control) configure(w http.ResponseWriter, request *http.Request) {
	var view corehttp.ConfigView
	var err error
	switch request.Method {
	case http.MethodGet:
		view = control.Config.Read()
	case http.MethodPut:
		var update corehttp.ConfigUpdate
		if err = corehttp.DecodeConfigRequest(w, request, &update); err == nil {
			view, err = control.Config.Save(update)
		} else {
			err = model.Problem("invalid_argument", err.Error())
		}
	case http.MethodPost:
		var apply corehttp.ConfigApply
		if err = corehttp.DecodeConfigRequest(w, request, &apply); err != nil || apply.ExpectedRevision == nil {
			err = model.Problem("invalid_argument", "apply requires expectedRevision")
		} else {
			view, err = control.Config.seal(*apply.ExpectedRevision)
		}
	default:
		w.Header().Set("Allow", "GET, PUT, POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	output := json.NewEncoder(w)
	if err == nil {
		if err := output.Encode(view); err != nil {
			panic(http.ErrAbortHandler)
		}
		return
	}
	var problem *model.Error
	if !errors.As(err, &problem) {
		problem = model.Problem("unavailable", "Trigger configuration operation failed")
	}
	code := http.StatusBadRequest
	switch problem.Code {
	case "conflict":
		code = http.StatusConflict
	case "unavailable":
		code = http.StatusServiceUnavailable
	}
	w.WriteHeader(code)
	if err := output.Encode(map[string]*model.Error{"error": problem}); err != nil {
		panic(http.ErrAbortHandler)
	}
}
