package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"registry-hub/internal/config"
)

func profilingTestService(t *testing.T, enabled bool) *Service {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	return &Service{
		ctx:    ctx,
		cancel: cancel,
		cfg: config.Config{
			Diagnostics: config.Diagnostics{Profiling: config.Profiling{Enabled: enabled, Duration: time.Second}},
			AdminAuth: config.Auth{
				Basic: []config.Credential{
					{Username: "observer", Password: "observer-test", Permissions: []string{"observe"}},
					{Username: "operator", Password: "operator-test", Permissions: []string{"task-admin"}},
				},
				Bearer: []config.Credential{{Token: "bearer-test", Permissions: []string{"task-admin"}}},
			},
			Limits: config.Limits{RequestTimeout: time.Second},
		},
		logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		metrics:     newMetrics(),
		limiter:     newRequestLimiter(100, 100, 100, 100),
		clientSlots: make(chan struct{}, 1),
		noAuthSlots: make(chan struct{}, 1),
	}
}

func assertProfileResponse(t *testing.T, handler http.Handler, method, path, user string, want int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, nil)
	if user != "" {
		r.SetBasicAuth(user, user+"-test")
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("%s %s returned %d, want %d: %s", method, path, w.Code, want, w.Body.String())
	}
	return w
}

func TestRuntimeProfilingRouteIsolationAndAuth(t *testing.T) {
	enabled := profilingTestService(t, true)
	admin := enabled.AdminHandler()
	disabled := profilingTestService(t, false).AdminHandler()
	for _, path := range []string{"/debug/pprof/trace", "/debug/pprof/profile"} {
		assertProfileResponse(t, disabled, http.MethodGet, path, "operator", http.StatusNotFound)
		assertProfileResponse(t, enabled.ClientHandler(), http.MethodGet, path, "", http.StatusBadRequest)
		w := assertProfileResponse(t, admin, http.MethodGet, path, "", http.StatusUnauthorized)
		if want := `Basic realm="registry-hub-admin", Bearer realm="registry-hub-admin"`; w.Header().Get("WWW-Authenticate") != want || !strings.Contains(w.Body.String(), "management authentication is required") {
			t.Fatalf("unexpected admin authentication response: %v %s", w.Header(), w.Body.String())
		}
		assertProfileResponse(t, admin, http.MethodGet, path, "observer", http.StatusForbidden)
		assertProfileResponse(t, admin, http.MethodHead, path, "operator", http.StatusNotFound)
		assertProfileResponse(t, admin, http.MethodPost, path, "operator", http.StatusNotFound)
		assertProfileResponse(t, admin, http.MethodGet, path+"?seconds=1", "operator", http.StatusBadRequest)
	}
	for _, path := range []string{"/debug/pprof", "/debug/pprof/", "/debug/pprof/heap", "/debug/pprof/goroutine", "/debug/pprof/trace/", "/debug/pprof/%74race"} {
		assertProfileResponse(t, admin, http.MethodGet, path, "operator", http.StatusNotFound)
		assertProfileResponse(t, http.DefaultServeMux, http.MethodGet, path, "", http.StatusNotFound)
	}
	assertProfileResponse(t, http.DefaultServeMux, http.MethodGet, "/debug/pprof/trace", "", http.StatusNotFound)
	assertProfileResponse(t, http.DefaultServeMux, http.MethodGet, "/debug/pprof/profile", "", http.StatusNotFound)
}

func TestRuntimeProfilingBusyUntilStopAfterCancellation(t *testing.T) {
	service := profilingTestService(t, true)
	started, stopping, allowStop, done := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	profile := runtimeProfile{
		start: func(io.Writer) error { close(started); return nil },
		stop:  func() { close(stopping); <-allowStop },
	}
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		defer close(done)
		request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/debug/pprof/trace", nil)
		service.serveRuntimeProfile(httptest.NewRecorder(), request, profile, maxRuntimeProfileBytes)
	}()
	finishStop := sync.OnceFunc(func() { close(allowStop) })
	t.Cleanup(func() {
		cancel()
		finishStop()
		awaitProfileEvent(t, done)
	})
	awaitProfileEvent(t, started)
	other := profilingTestService(t, true).AdminHandler()
	assertProfileResponse(t, other, http.MethodGet, "/debug/pprof/profile", "operator", http.StatusConflict)
	cancel()
	awaitProfileEvent(t, stopping)
	assertProfileResponse(t, other, http.MethodGet, "/debug/pprof/profile", "operator", http.StatusConflict)
	finishStop()
	awaitProfileEvent(t, done)
	assertFakeProfileRecovery(t, service)
}

func awaitProfileEvent(t *testing.T, event <-chan struct{}) {
	t.Helper()
	select {
	case <-event:
	case <-time.After(5 * time.Second):
		t.Fatal("profiling lifecycle event did not occur")
	}
}

func assertFakeProfileRecovery(t *testing.T, service *Service) {
	t.Helper()
	service.cfg.Diagnostics.Profiling.Duration = time.Millisecond
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/debug/pprof/profile", nil)
	profile := runtimeProfile{
		start: func(w io.Writer) error { _, err := io.WriteString(w, "test data"); return err },
		stop:  func() {},
	}
	service.serveRuntimeProfile(w, r, profile, maxRuntimeProfileBytes)
	if w.Code != http.StatusOK || w.Body.String() != "test data" || runtimeProfileActive.Load() {
		t.Fatalf("profiling did not recover: status=%d body=%q slot=%t", w.Code, w.Body.String(), runtimeProfileActive.Load())
	}
}

func assertNoRuntimeProfileFiles(t *testing.T, dir string) {
	t.Helper()
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("temporary profiles remain: %v, %v", entries, err)
	}
}

func TestRuntimeProfilingStartFailureReleasesSlot(t *testing.T) {
	service := profilingTestService(t, true)
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	profile := runtimeProfile{
		start: func(io.Writer) error { return errors.New("runtime start failed") },
		stop:  func() { t.Error("Stop was called after a failed Start") },
	}
	for range 2 {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/debug/pprof/trace", nil)
		service.serveRuntimeProfile(w, r, profile, maxRuntimeProfileBytes)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("capture returned %d, want 500: %s", w.Code, w.Body.String())
		}
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("temporary profiles remained after Start error: %v, %v", entries, err)
	}
}
