// Package alert serves a Prometheus Alertmanager-compatible webhook that
// immediately forks a live multi-VM topology when an incident alert arrives.
package alert

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/wellavelino/vx-ramify/internal/errs"
)

const (
	Copying = "copying"
	Running = "running"
	Done    = "done"
	Failed  = "failed"

	minToken   = 20
	maxBody    = 1 << 20
	retryAfter = time.Minute
)

// Incident records the latest alert-triggered fork and handler execution.
type Incident struct {
	State      string    `json:"state"`
	ReceivedAt time.Time `json:"received_at"`
	Fork       any       `json:"fork,omitempty"`
	Error      string    `json:"error,omitempty"`

	failedAt time.Time
}

// Server handles one active incident at a time.
type Server struct {
	Token string
	Now   func() time.Time
	Held  func() (string, error)
	Fork  func(ctx context.Context) (any, error)
	Then  func(ctx context.Context, fork any) error
	Logf  func(format string, args ...any)

	mu   sync.Mutex
	last *Incident
	jobs sync.WaitGroup
}

// CheckAddress accepts loopback, RFC1918 private, or CGNAT (100.64.0.0/10) addresses.
func CheckAddress(addr string) error {
	ap, err := netip.ParseAddrPort(addr)
	if err != nil {
		return errs.Refusedf("--listen %q is not <ip>:<port>", addr)
	}
	ip := ap.Addr().Unmap()
	if !ip.IsLoopback() && !ip.IsPrivate() && !netip.MustParsePrefix("100.64.0.0/10").Contains(ip) {
		return errs.Refusedf("--listen %s: use a loopback or private address (bearer token is unencrypted)", addr)
	}
	return nil
}

// ReadToken reads the bearer token from a mode-0600 file.
func ReadToken(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", errs.Refusedf("--token-file: %v", err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", errs.Refusedf("--token-file: %v", err)
	}
	if !st.Mode().IsRegular() {
		return "", errs.Refusedf("--token-file %s must be a regular file", path)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return "", errs.Refusedf("--token-file %s is readable by others: run `chmod 600 %s`", path, path)
	}
	b, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return "", errs.Refusedf("--token-file: %v", err)
	}
	token := strings.TrimSpace(string(b))
	if len(token) < minToken || strings.ContainsAny(token, " \t\r\n") {
		return "", errs.Refusedf("--token-file %s must contain a single token of at least %d characters", path, minToken)
	}
	return token, nil
}

// Run serves POST/GET /alert on l until ctx is canceled.
func (s *Server) Run(ctx context.Context, l net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /alert", func(w http.ResponseWriter, r *http.Request) { s.alert(ctx, w, r) })
	mux.HandleFunc("GET /alert", s.show)
	srv := &http.Server{
		Handler:           s.authorized(mux),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(l) }()
	var err error
	select {
	case <-ctx.Done():
	case err = <-served:
	}
	cancel()
	_ = srv.Close()
	s.update(func() {})
	s.jobs.Wait()
	return err
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

func (s *Server) authorized(next http.Handler) http.Handler {
	want := sha256.Sum256([]byte("Bearer " + s.Token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			reply(w, http.StatusUnauthorized, map[string]string{"error": "send Authorization: Bearer <token>"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// alert reads only status=="resolved" from the payload to prevent untrusted
// alert text from reaching downstream commands or AI agents.
func (s *Server) alert(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		reply(w, http.StatusBadRequest, map[string]string{"error": "alert body unreadable or exceeds 1 MiB"})
		return
	}
	var msg struct {
		Status string `json:"status"`
	}
	if json.Unmarshal(body, &msg) == nil && msg.Status == "resolved" {
		reply(w, http.StatusOK, map[string]string{"ignored": "alert is resolved"})
		return
	}
	ignored, err := s.start(ctx)
	switch {
	case err != nil:
		reply(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
	case ignored != "":
		reply(w, http.StatusOK, map[string]string{"ignored": ignored})
	default:
		reply(w, http.StatusAccepted, map[string]string{"state": Copying})
	}
}

func (s *Server) start(ctx context.Context) (ignored string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return "vx-ramify is stopping", nil
	}
	if s.last != nil && s.last.State == Copying {
		return "copies are already being created", nil
	}
	defer func() {
		if ignored != "" {
			s.logf("ignored alert: %s", ignored)
		}
	}()
	if s.last != nil && s.last.State == Running {
		return "handler for the last alert is still running", nil
	}
	if s.last != nil && !s.last.failedAt.IsZero() && s.now().Sub(s.last.failedAt) < retryAfter {
		return "last fork failed less than " + retryAfter.String() + " ago", nil
	}
	if s.Held != nil {
		held, herr := s.Held()
		if held != "" || herr != nil {
			return held, herr
		}
	}
	s.logf("alert received: forking live system")
	in := &Incident{State: Copying, ReceivedAt: s.now().UTC()}
	s.last = in
	s.jobs.Go(func() { s.handle(ctx, in) })
	return "", nil
}

func (s *Server) handle(ctx context.Context, in *Incident) {
	forkRes, err := s.Fork(ctx)
	if err != nil {
		s.logf("fork failed: %v", err)
		s.update(func() { in.State, in.Error, in.failedAt = Failed, err.Error(), s.now() })
		return
	}
	if s.Then == nil {
		s.update(func() { in.State, in.Fork = Done, forkRes })
		return
	}
	s.update(func() { in.State, in.Fork = Running, forkRes })
	if err := s.Then(ctx, forkRes); err != nil {
		s.logf("handler failed: %v", err)
		s.update(func() { in.State, in.Error = Failed, err.Error() })
		return
	}
	s.logf("handler finished")
	s.update(func() { in.State = Done })
}

func (s *Server) update(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

func (s *Server) show(w http.ResponseWriter, _ *http.Request) {
	var last *Incident
	s.update(func() {
		if s.last != nil {
			cp := *s.last
			last = &cp
		}
	})
	if last == nil {
		reply(w, http.StatusOK, map[string]string{"state": "waiting"})
		return
	}
	reply(w, http.StatusOK, last)
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
