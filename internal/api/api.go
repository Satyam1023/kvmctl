// Package api exposes vm.Service over HTTP/JSON.
package api

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Satyam1023/kvmctl/internal/vm"
)

const maxBodyBytes = 1 << 20

// Options configures the HTTP handler.
type Options struct {
	// Token is the required bearer token. Empty disables authentication.
	Token  string
	Logger *slog.Logger
}

type server struct {
	svc   *vm.Service
	token []byte
	log   *slog.Logger
}

// New returns the HTTP handler for the kvmctl API.
func New(svc *vm.Service, opts Options) http.Handler {
	s := &server{svc: svc, token: []byte(opts.Token), log: opts.Logger}
	if s.log == nil {
		s.log = slog.Default()
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /v1/vms", s.listVMs)
	mux.HandleFunc("POST /v1/vms", s.createVM)
	mux.HandleFunc("GET /v1/vms/{name}", s.getVM)
	mux.HandleFunc("DELETE /v1/vms/{name}", s.deleteVM)
	mux.HandleFunc("POST /v1/vms/{name}/start", s.startVM)
	mux.HandleFunc("POST /v1/vms/{name}/stop", s.stopVM)
	mux.HandleFunc("POST /v1/vms/{name}/reboot", s.rebootVM)
	mux.HandleFunc("GET /v1/vms/{name}/snapshots", s.listSnapshots)
	mux.HandleFunc("POST /v1/vms/{name}/snapshots", s.createSnapshot)
	mux.HandleFunc("POST /v1/vms/{name}/snapshots/{snap}/revert", s.revertSnapshot)
	mux.HandleFunc("DELETE /v1/vms/{name}/snapshots/{snap}", s.deleteSnapshot)

	return s.withRequestID(s.withLogging(s.withRecover(s.withAuth(mux))))
}

// ---- handlers ----

func (s *server) healthz(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.Ping(r.Context()); err != nil {
		s.log.ErrorContext(r.Context(), "health check failed", "err", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable", "hypervisor is not reachable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *server) listVMs(w http.ResponseWriter, r *http.Request) {
	vms, err := s.svc.List(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if vms == nil {
		vms = []vm.VM{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"vms": vms})
}

func (s *server) createVM(w http.ResponseWriter, r *http.Request) {
	var spec vm.Spec
	if !s.decode(w, r, &spec) {
		return
	}
	v, err := s.svc.Create(r.Context(), spec)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("Location", "/v1/vms/"+v.Name)
	writeJSON(w, http.StatusCreated, v)
}

func (s *server) getVM(w http.ResponseWriter, r *http.Request) {
	v, err := s.svc.Get(r.Context(), r.PathValue("name"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) deleteVM(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.Delete(r.Context(), r.PathValue("name")); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) startVM(w http.ResponseWriter, r *http.Request) {
	v, err := s.svc.Start(r.Context(), r.PathValue("name"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) stopVM(w http.ResponseWriter, r *http.Request) {
	force := false
	if f := r.URL.Query().Get("force"); f != "" {
		var err error
		if force, err = strconv.ParseBool(f); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_argument", "force must be true or false")
			return
		}
	}
	if err := s.svc.Stop(r.Context(), r.PathValue("name"), force); err != nil {
		s.fail(w, r, err)
		return
	}
	if force {
		writeJSON(w, http.StatusOK, map[string]string{"status": "stopped"})
		return
	}
	// ACPI shutdown is a request to the guest; it may take a while or be ignored.
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "stopping"})
}

func (s *server) rebootVM(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.Reboot(r.Context(), r.PathValue("name")); err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "rebooting"})
}

func (s *server) listSnapshots(w http.ResponseWriter, r *http.Request) {
	snaps, err := s.svc.ListSnapshots(r.Context(), r.PathValue("name"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if snaps == nil {
		snaps = []vm.Snapshot{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"snapshots": snaps})
}

func (s *server) createSnapshot(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if !s.decode(w, r, &req) {
		return
	}
	snap, err := s.svc.CreateSnapshot(r.Context(), r.PathValue("name"), req.Name, req.Description)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, snap)
}

func (s *server) revertSnapshot(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.RevertSnapshot(r.Context(), r.PathValue("name"), r.PathValue("snap")); err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "reverted"})
}

func (s *server) deleteSnapshot(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.DeleteSnapshot(r.Context(), r.PathValue("name"), r.PathValue("snap")); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- helpers ----

// decode reads a single JSON object into dst, rejecting unknown fields, trailing data and bodies
// over maxBodyBytes. On failure it writes the error response and returns false.
func (s *server) decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	err := dec.Decode(dst)
	if err == nil && dec.More() {
		err = errors.New("request body must contain a single JSON object")
	}
	if err == nil {
		if _, extra := dec.Token(); extra != io.EOF {
			err = errors.New("request body must contain a single JSON object")
		}
	}
	if err == nil {
		return true
	}
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		writeError(w, http.StatusRequestEntityTooLarge, "too_large",
			fmt.Sprintf("request body is larger than %d bytes", maxBodyBytes))
		return false
	}
	writeError(w, http.StatusBadRequest, "invalid_argument", "invalid JSON: "+err.Error())
	return false
}

// fail maps a service error to an HTTP response. Unexpected errors are logged in full and
// reported to the client without details.
func (s *server) fail(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, vm.ErrInvalid):
		writeError(w, http.StatusBadRequest, "invalid_argument", err.Error())
	case errors.Is(err, vm.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, vm.ErrConflict):
		writeError(w, http.StatusConflict, "already_exists", err.Error())
	case errors.Is(err, vm.ErrInvalidState):
		writeError(w, http.StatusConflict, "failed_precondition", err.Error())
	default:
		s.log.ErrorContext(r.Context(), "request failed", "err", err,
			"request_id", w.Header().Get("X-Request-ID"))
		writeError(w, http.StatusInternalServerError, "internal",
			"internal error; see server logs for request "+w.Header().Get("X-Request-ID"))
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

// ---- middleware ----

func (s *server) withAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(s.token) == 0 || r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(got), s.token) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="kvmctl"`)
			writeError(w, http.StatusUnauthorized, "unauthenticated", "missing or invalid bearer token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-ID")
		if id == "" || len(id) > 64 {
			b := make([]byte, 8)
			_, _ = rand.Read(b)
			id = hex.EncodeToString(b)
		}
		w.Header().Set("X-Request-ID", id)
		next.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (s *server) withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		s.log.InfoContext(r.Context(), "request",
			"method", r.Method, "path", r.URL.Path, "status", rec.status,
			"duration_ms", time.Since(start).Milliseconds(),
			"request_id", w.Header().Get("X-Request-ID"))
	})
}

func (s *server) withRecover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if p := recover(); p != nil {
				if p == http.ErrAbortHandler {
					panic(p)
				}
				s.log.ErrorContext(r.Context(), "panic", "panic", p,
					"request_id", w.Header().Get("X-Request-ID"))
				writeError(w, http.StatusInternalServerError, "internal", "internal error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}
