package server

import (
	"net/http"

	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

func (s *Server) registerWatchdogEvidence(api *httpAPI) {
	if s.config.watchdogEvidenceToken != "" {
		api.router.Get(sessionpkg.WatchdogEvidencePath, func(w http.ResponseWriter, request *http.Request) {
			if !api.admit(w, request) {
				return
			}
			defer func() { <-api.inFlight }()
			s.watchdogEvidenceHTTP(w, request)
		})
	}
}
