package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

func (c Config) WithManagedWatchdogEvidenceToken(token string) Config {
	c.WatchdogEvidenceTokenFile = ""
	c.watchdogEvidenceToken = token
	return c
}

func (c MassdConfig) watchdogBinding() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(c.Endpoint+"\x00"+c.Socket+"\x00"+c.TokenFile)))
}

func (c Config) readWatchdogEvidenceToken() (string, error) {
	if c.WatchdogEvidenceTokenFile == "" {
		return c.watchdogEvidenceToken, nil
	}
	token, err := ReadOperatorToken(c.WatchdogEvidenceTokenFile)
	if err != nil {
		return "", model.Problem("invalid_argument", "watchdogEvidenceTokenFile must contain a private bearer token")
	}
	return token, nil
}

func (s *Server) watchdogEvidenceHTTP(w http.ResponseWriter, request *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	token, ok := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
	provided, expected := sha256.Sum256([]byte(token)), sha256.Sum256([]byte(s.config.watchdogEvidenceToken))
	if !ok || s.config.watchdogEvidenceToken == "" || subtle.ConstantTimeCompare(provided[:], expected[:]) != 1 ||
		request.Header.Get("Origin") != "" || request.Header.Get("Sec-Fetch-Site") != "" {
		s.fail(w, model.Problem("not_found", "route not found"))
		return
	}
	if !s.admitting.Load() {
		s.fail(w, model.Problem("unavailable", "Watchdog evidence is not available"))
		return
	}
	if s.config.SupervisorGeneration != "" &&
		(s.config.Massd == nil || request.Header.Get(corehttp.WatchdogBindingHeader) != s.config.Massd.watchdogBinding()) {
		s.fail(w, model.Problem("unavailable", "Watchdog MASS connection no longer matches Core"))
		return
	}
	ctx, cancel := context.WithTimeout(request.Context(), 5*time.Second)
	defer cancel()
	evidence, err := s.collectWatchdogEvidence(ctx, time.Now().UTC())
	if err != nil {
		s.fail(w, model.Problem("unavailable", "Watchdog evidence is not available"))
		return
	}
	body, err := s.responseJSON(ctx, evidence)
	if err != nil {
		s.fail(w, model.Problem("unavailable", "Watchdog evidence is not available"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, body+"\n")
}
