package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"
	"time"

	"github.com/zoumo/mass/massd/pkg/resource"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

func (s *Server) componentConfigHTTP(w http.ResponseWriter, request *http.Request) {
	token, ok := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
	provided, expected := sha256.Sum256([]byte(token)), sha256.Sum256([]byte(s.config.ComponentConfigToken))
	if !ok || s.config.ComponentConfigToken == "" || subtle.ConstantTimeCompare(provided[:], expected[:]) != 1 ||
		request.Header.Get(corehttp.GenerationHeader) != s.config.SupervisorGeneration ||
		request.Host != s.listener.Addr().String() {
		s.fail(w, model.Problem("not_found", "route not found"))
		return
	}
	if !s.admitting.Load() {
		s.fail(w, model.Problem("unavailable", "Core configuration is not accepting requests"))
		return
	}
	config := s.config.ComponentConfig
	if request.URL.Path == corehttp.ExecutionConfigPath {
		ctx, cancel := context.WithTimeout(request.Context(), time.Second)
		defer cancel()
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set(corehttp.GenerationHeader, s.config.SupervisorGeneration)
		s.write(w, http.StatusOK, corehttp.ExecutionConfig{State: s.executionConfiguration(ctx)})
		return
	}
	if request.URL.Path == corehttp.WatchdogMASSPath {
		mass := s.config.Massd
		if mass == nil {
			s.fail(w, model.Problem("unavailable", "Core has no external MASS connection"))
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set(corehttp.GenerationHeader, s.config.SupervisorGeneration)
		s.write(w, http.StatusOK, corehttp.WatchdogMASS{Endpoint: mass.Endpoint, Socket: mass.Socket, TokenFile: mass.TokenFile, Binding: mass.watchdogBinding()})
		return
	}
	if request.Method == http.MethodGet {
		s.write(w, http.StatusOK, config.Read())
		return
	}
	if request.Method == http.MethodPost {
		var input corehttp.ConfigApply
		if err := corehttp.DecodeConfigRequest(w, request, &input); err != nil || input.ExpectedRevision == nil {
			s.fail(w, model.Problem("invalid_argument", "apply requires expectedRevision"))
			return
		}
		view, err := config.SealForApply(*input.ExpectedRevision)
		if err != nil {
			s.fail(w, err)
			return
		}
		s.write(w, http.StatusOK, view)
		return
	}
	var input corehttp.ConfigUpdate
	if err := corehttp.DecodeConfigRequest(w, request, &input); err != nil {
		s.fail(w, model.Problem("invalid_argument", err.Error()))
		return
	}
	view, err := config.Save(input)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.write(w, http.StatusOK, view)
}

func (s *Server) executionConfiguration(ctx context.Context) string {
	mass, err := s.massClient()
	if err != nil {
		return "unavailable"
	}
	defer mass.Close()
	var runtimes []resource.Runtime
	if err := mass.ListRuntimes(ctx, resource.RuntimeQuery{}, &runtimes); err != nil {
		return "unavailable"
	}
	configured := make(map[string]bool, len(runtimes))
	for _, runtime := range runtimes {
		configured[runtime.Metadata.Name] = true
	}
	sessions := s.config.Sessions
	if !configured[sessions.Router.RuntimeRef] || !configured[sessions.Issue.RuntimeRef] {
		return "not_configured"
	}
	for _, template := range sessions.Ticket.Templates {
		if !configured[template.RuntimeRef] {
			return "not_configured"
		}
	}
	return "configured"
}
