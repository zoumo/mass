package watchdog

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/zoumo/mass/internal/childproc"
	"github.com/zoumo/mass/internal/httpaddress"
	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/transport/unixsocket"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

const (
	Prefix          = "/apis/watchdog/v1"
	CheckPath       = Prefix + "/check"
	StatusPath      = Prefix + "/status"
	ConfigPath      = Prefix + "/config"
	ShutdownTimeout = releaseTimeout + 3*time.Second
)

type Options struct {
	StateDir      string
	CoreOrigin    string
	EvidenceToken string
	MassEndpoint  string
	MassSocket    string
	MassToken     string
	MassBinding   string
	ControlToken  string
	Generation    string
	Initial       Settings
	AcquireLock   func(string) error
}

type Ready struct {
	Endpoint   string `json:"endpoint"`
	Generation string `json:"generation,omitempty"`
	Status     string `json:"status"`
}

type Status struct {
	Running            bool    `json:"running"`
	Periodic           bool    `json:"periodic"`
	PendingRound       string  `json:"pendingRound,omitempty"`
	Latest             *Result `json:"latest,omitempty"`
	StorageUnavailable bool    `json:"storageUnavailable,omitempty"`
}

type service struct {
	options  Options
	settings Settings
	applied  uint64
	store    *storage
	address  string
	http     *http.Client
	gate     chan struct{}

	mu             sync.RWMutex
	journal        journal
	storageFailure bool
}

func Run(ctx context.Context, listener net.Listener, options Options, ready io.Writer) (result error) {
	defer listener.Close()
	published := false
	defer func() {
		if result == nil || published || options.Generation == "" || ctx.Err() != nil {
			return
		}
		status := "configuration_unavailable"
		if errors.Is(result, childproc.ErrLockHeld) {
			status = "slot_conflict"
		}
		result = errors.Join(result, json.NewEncoder(ready).Encode(Ready{Generation: options.Generation, Status: status}))
	}()
	bind, ok := listener.Addr().(*net.TCPAddr)
	if !ok || !bind.IP.IsLoopback() {
		return errors.New("watchdog control listener must bind a loopback IP")
	}
	if err := options.validate(); err != nil {
		return err
	}
	store, err := openStorage(options.StateDir, options.AcquireLock, true)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, store.release()) }()
	saved, err := store.config()
	if errors.Is(err, os.ErrNotExist) {
		saved = configRecord{Revision: 1, Settings: options.Initial}
	} else if err != nil {
		return err
	}
	worker := &service{
		options: options, settings: saved.Settings, applied: saved.Revision, store: store,
		address: listener.Addr().String(), gate: make(chan struct{}, 1),
		http: &http.Client{
			Transport:     &http.Transport{},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	defer worker.http.CloseIdleConnections()
	if err := worker.loadJournal(); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	saved.LastEffective = saved.Revision
	if err := store.save(configFile, saved); err != nil {
		return err
	}
	life, stop := context.WithCancel(ctx)
	defer stop()
	server := &http.Server{
		Handler: worker, BaseContext: func(net.Listener) context.Context { return life },
		ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second,
		WriteTimeout: DefaultTimeout + ShutdownTimeout, MaxHeaderBytes: 16 << 10,
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	defer server.Close()
	published = true
	if err := json.NewEncoder(ready).Encode(Ready{Endpoint: "http://" + worker.address, Generation: options.Generation, Status: "ready"}); err != nil {
		return err
	}
	periodic := make(chan struct{})
	go func() {
		defer close(periodic)
		worker.schedule(life)
	}()
	select {
	case <-life.Done():
	case err := <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			result = err
		}
	}
	stop()
	shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), ShutdownTimeout)
	defer cancel()
	result = errors.Join(result, server.Shutdown(shutdown))
	<-periodic
	worker.gate <- struct{}{}
	store.mu.Lock()
	defer store.mu.Unlock()
	return result
}

func (options *Options) validate() error {
	core, err := httpaddress.ParseOrigin(options.CoreOrigin)
	if err != nil {
		return err
	}
	coreIP, _ := netip.ParseAddr(core.Hostname())
	if core.Scheme != "https" && !coreIP.IsLoopback() {
		return errors.New("watchdog evidence requires HTTPS or a loopback Core origin")
	}
	options.CoreOrigin = core.String()
	if _, err := client.WebSocketEndpoint(options.MassEndpoint); err != nil {
		return err
	}
	if options.MassSocket != "" {
		if err := unixsocket.ValidatePath(options.MassSocket); err != nil {
			return err
		}
		if options.MassToken == "" {
			return errors.New("watchdog MASS socket requires a private bearer token")
		}
	}
	if options.EvidenceToken == "" || options.ControlToken == "" || options.EvidenceToken == options.ControlToken ||
		(options.MassToken != "" && (options.MassToken == options.EvidenceToken || options.MassToken == options.ControlToken)) ||
		strings.ContainsAny(options.EvidenceToken+options.ControlToken+options.MassToken, " \r\n\t") {
		return errors.New("watchdog requires separate evidence, control and MASS credentials")
	}
	return options.Initial.validate()
}

func (service *service) loadJournal() error {
	err := service.store.read(roundFile, &service.journal)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if service.journal.Pending == nil && service.journal.Latest == nil {
		return errors.New("invalid empty Watchdog round journal")
	}
	if pending := service.journal.Pending; pending != nil {
		id, err := uuid.Parse(pending.ID)
		if err != nil || id.String() != pending.ID || pending.Result.RoundID != pending.ID ||
			!runtimeName.MatchString(pending.Runtime) || pending.MassEndpoint == "" ||
			(pending.Result.SessionID != "" && (!pending.Dispatched || resource.ValidateSessionID(pending.Result.SessionID) != nil)) {
			return errors.New("invalid saved Watchdog pending round")
		}
	}
	return nil
}

func (service *service) enter(ctx context.Context) bool {
	select {
	case service.gate <- struct{}{}:
		if ctx.Err() == nil {
			return true
		}
		<-service.gate
	default:
	}
	return false
}

func (service *service) schedule(ctx context.Context) {
	backoff := time.Duration(0)
	for ctx.Err() == nil {
		if service.enter(ctx) {
			service.mu.RLock()
			pending := service.journal.Pending != nil
			service.mu.RUnlock()
			if !pending && service.settings.Interval == 0 {
				<-service.gate
				return
			}
			result := service.runRound(ctx, service.settings.Timeout)
			<-service.gate
			switch result.Reason {
			case "evidence_unavailable", "release_unconfirmed", "original_massd_required", "massd_unavailable", "runtime_unavailable", "state_unavailable":
				backoff = min(time.Minute, max(time.Second, 2*backoff))
			default:
				backoff = 0
			}
		}
		delay := max(service.settings.Interval, backoff)
		if delay == 0 {
			delay = time.Second
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (service *service) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if request.Host != service.address || request.Header.Get("Origin") != "" || request.Header.Get("Sec-Fetch-Site") != "" {
		writeProblem(w, http.StatusForbidden, "forbidden", "foreign Watchdog request")
		return
	}
	if service.options.Generation != "" || request.URL.Path != "/readyz" {
		token, ok := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
		provided, expected := sha256.Sum256([]byte(token)), sha256.Sum256([]byte(service.options.ControlToken))
		if !ok || subtle.ConstantTimeCompare(provided[:], expected[:]) != 1 {
			writeProblem(w, http.StatusUnauthorized, "unauthorized", "Watchdog control credential is required")
			return
		}
	}
	if service.options.Generation != "" {
		if request.Header.Get(corehttp.GenerationHeader) != service.options.Generation {
			writeProblem(w, http.StatusNotFound, "not_found", "unknown Watchdog generation")
			return
		}
		w.Header().Set(corehttp.GenerationHeader, service.options.Generation)
	}
	if request.URL.Path == "/readyz" && request.Method == http.MethodGet {
		service.mu.RLock()
		failed := service.storageFailure
		service.mu.RUnlock()
		if failed {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set(corehttp.GenerationHeader, service.options.Generation)
		w.WriteHeader(http.StatusOK)
		return
	}
	switch request.URL.Path {
	case CheckPath:
		if request.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		service.check(w, request)
	case StatusPath:
		if request.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		service.mu.RLock()
		status := Status{
			Running: len(service.gate) != 0, Periodic: service.settings.Interval > 0,
			Latest: service.journal.Latest, StorageUnavailable: service.storageFailure,
		}
		if service.journal.Pending != nil {
			status.PendingRound = service.journal.Pending.ID
		}
		service.mu.RUnlock()
		writeJSON(w, http.StatusOK, status)
	case ConfigPath:
		service.configuration(w, request)
	case ConfigPath + "/apply":
		if service.options.Generation == "" {
			writeProblem(w, http.StatusNotFound, "not_found", "unknown Watchdog route")
			return
		}
		if request.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		var apply corehttp.ConfigApply
		if err := corehttp.DecodeConfigRequest(w, request, &apply); err != nil || apply.ExpectedRevision == nil {
			writeProblem(w, http.StatusBadRequest, "invalid_argument", "apply requires expectedRevision")
			return
		}
		view, err := service.store.seal(service.applied, *apply.ExpectedRevision)
		service.writeConfiguration(w, view, err)
	default:
		writeProblem(w, http.StatusNotFound, "not_found", "unknown Watchdog route")
	}
}

func (service *service) check(w http.ResponseWriter, request *http.Request) {
	timeout := service.settings.Timeout
	if raw := request.URL.Query().Get("timeout"); raw != "" {
		var err error
		timeout, err = time.ParseDuration(raw)
		if err != nil || timeout <= 0 || timeout > DefaultTimeout {
			writeProblem(w, http.StatusBadRequest, "invalid_argument", "Watchdog timeout must be positive and at most 2m")
			return
		}
	}
	if !service.enter(request.Context()) {
		writeProblem(w, http.StatusConflict, "conflict", "a Watchdog round is already in progress")
		return
	}
	defer func() { <-service.gate }()
	writeJSON(w, http.StatusOK, service.runRound(request.Context(), timeout))
}

func (service *service) configuration(w http.ResponseWriter, request *http.Request) {
	var update *corehttp.ConfigUpdate
	switch request.Method {
	case http.MethodGet:
	case http.MethodPut:
		update = new(corehttp.ConfigUpdate)
		if err := corehttp.DecodeConfigRequest(w, request, update); err != nil {
			writeProblem(w, http.StatusBadRequest, "invalid_argument", err.Error())
			return
		}
	default:
		methodNotAllowed(w, http.MethodGet+", "+http.MethodPut)
		return
	}
	view, err := service.store.configuration(service.applied, update)
	service.writeConfiguration(w, view, err)
}

func (service *service) writeConfiguration(w http.ResponseWriter, view corehttp.ConfigView, err error) {
	if err != nil {
		var problem *model.Error
		switch {
		case errors.As(err, &problem) && problem.Code == "conflict":
			writeProblem(w, http.StatusConflict, problem.Code, problem.Message)
		case errors.As(err, &problem):
			writeProblem(w, http.StatusBadRequest, problem.Code, problem.Message)
		default:
			writeProblem(w, http.StatusServiceUnavailable, "unavailable", "Watchdog configuration is unavailable")
		}
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func methodNotAllowed(w http.ResponseWriter, methods string) {
	w.Header().Set("Allow", methods)
	writeProblem(w, http.StatusMethodNotAllowed, "invalid_argument", "method not allowed")
}

func writeProblem(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]*model.Error{"error": model.Problem(code, message)})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		panic(http.ErrAbortHandler)
	}
}
