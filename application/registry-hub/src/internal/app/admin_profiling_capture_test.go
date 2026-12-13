package app

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRuntimeProfilingSizeLimitStopsAndCleansUp(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	service := profilingTestService(t, true)
	service.cfg.Diagnostics.Profiling.Duration = 30 * time.Second
	written := make(chan error, 1)
	profile := runtimeProfile{
		start: func(writer io.Writer) error {
			go func() {
				if _, err := io.WriteString(writer, "test"); err != nil {
					written <- err
					return
				}
				n, err := io.WriteString(writer, "!")
				if n != 0 {
					t.Errorf("wrote %d bytes past the size limit", n)
				}
				written <- err
			}()
			return nil
		},
		stop: func() {
			if err := <-written; !errors.Is(err, errRuntimeProfileTooLarge) {
				t.Errorf("profile writer returned %v, want size limit error", err)
			}
			if !runtimeProfileActive.Load() {
				t.Error("profiling slot was released before Stop")
			}
		},
	}
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/debug/pprof/trace", nil)
		service.serveRuntimeProfile(response, r, profile, 4)
	}()
	awaitProfileEvent(t, done)
	if response.Code != http.StatusInternalServerError || !strings.Contains(response.Body.String(), "PROFILING_TOO_LARGE") {
		t.Fatalf("capture returned %d with body %q", response.Code, response.Body.String())
	}
	assertNoRuntimeProfileFiles(t, dir)
	assertFakeProfileRecovery(t, service)
}

type failingProfileDestination struct{ err error }

func (w failingProfileDestination) Write([]byte) (int, error) { return 0, w.err }

func TestRuntimeProfilingWriteFailureStopsCollection(t *testing.T) {
	diskErr := errors.New("temporary storage write failed")
	stopped := false
	profile := runtimeProfile{
		start: func(writer io.Writer) error { _, _ = io.WriteString(writer, "profile"); return nil },
		stop:  func() { stopped = true },
	}
	start := time.Now()
	err := profile.collect(t.Context(), failingProfileDestination{diskErr}, 5*time.Second, maxRuntimeProfileBytes)
	if !stopped || time.Since(start) >= 5*time.Second || !errors.Is(err, errRuntimeProfileWrite) || !errors.Is(err, diskErr) {
		t.Fatalf("profile write failure returned %v, stopped=%t, elapsed=%s", err, stopped, time.Since(start))
	}
}

func TestRuntimeProfilingShutdownStopsCollection(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	service := profilingTestService(t, true)
	service.cfg.Diagnostics.Profiling.Duration = 30 * time.Second
	started, stopped, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	profile := runtimeProfile{
		start: func(writer io.Writer) error {
			_, err := io.WriteString(writer, "partial profile")
			close(started)
			return err
		},
		stop: func() { close(stopped) },
	}
	response := httptest.NewRecorder()
	go func() {
		defer close(done)
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/debug/pprof/trace", nil)
		service.serveRuntimeProfile(response, r, profile, maxRuntimeProfileBytes)
	}()
	t.Cleanup(func() { awaitProfileEvent(t, done) })
	t.Cleanup(service.BeginShutdown)
	awaitProfileEvent(t, started)
	service.BeginShutdown()
	awaitProfileEvent(t, stopped)
	awaitProfileEvent(t, done)
	if response.Code != http.StatusServiceUnavailable || runtimeProfileActive.Load() {
		t.Fatalf("capture returned %d after shutdown, slot active: %t", response.Code, runtimeProfileActive.Load())
	}
	assertNoRuntimeProfileFiles(t, dir)
	assertFakeProfileRecovery(t, profilingTestService(t, true))
}
