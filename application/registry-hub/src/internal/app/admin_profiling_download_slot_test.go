package app

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type pausedProfileDownload struct {
	*httptest.ResponseRecorder
	started     chan struct{}
	finish      chan struct{}
	release     func()
	deadline    time.Time
	interrupted atomic.Bool
}

func (w *pausedProfileDownload) Write(data []byte) (int, error) {
	close(w.started)
	<-w.finish
	if w.interrupted.Load() {
		return 0, os.ErrDeadlineExceeded
	}
	return w.ResponseRecorder.Write(data)
}

func (w *pausedProfileDownload) SetWriteDeadline(deadline time.Time) error {
	if !deadline.After(time.Now()) {
		w.interrupted.Store(true)
		w.release()
	} else {
		w.deadline = deadline
	}
	return nil
}

func TestRuntimeProfilingBusyUntilDownloadCompletes(t *testing.T) {
	testPausedRuntimeProfileDownload(t, false)
}

func TestRuntimeProfilingShutdownInterruptsDownload(t *testing.T) {
	testPausedRuntimeProfileDownload(t, true)
}

func testPausedRuntimeProfileDownload(t *testing.T, shutdown bool) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	service := profilingTestService(t, true)
	service.cfg.Diagnostics.Profiling.Duration = time.Millisecond
	profile := runtimeProfile{
		start: func(w io.Writer) error { _, err := io.WriteString(w, "test data"); return err },
		stop:  func() {},
	}
	response := &pausedProfileDownload{
		ResponseRecorder: httptest.NewRecorder(),
		started:          make(chan struct{}),
		finish:           make(chan struct{}),
	}
	response.release = sync.OnceFunc(func() { close(response.finish) })
	done := make(chan struct{})
	t.Cleanup(func() {
		response.release()
		awaitProfileEvent(t, done)
	})
	go func() {
		defer close(done)
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/debug/pprof/trace", nil)
		service.serveRuntimeProfile(response, request, profile, maxRuntimeProfileBytes)
	}()
	awaitProfileEvent(t, response.started)
	if remaining := time.Until(response.deadline); remaining < 55*time.Second || remaining > time.Minute {
		t.Errorf("download write deadline is %s away, want about 60 seconds", remaining)
	}
	assertProfileResponse(t, service.AdminHandler(), http.MethodGet, "/debug/pprof/profile", "operator", http.StatusConflict)
	if shutdown {
		service.BeginShutdown()
	} else {
		response.release()
	}
	awaitProfileEvent(t, done)
	want := "test data"
	if shutdown {
		want = ""
	}
	if response.Body.String() != want || response.interrupted.Load() != shutdown || runtimeProfileActive.Load() {
		t.Fatalf("download returned %q, interrupted=%t, slot active=%t", response.Body.String(), response.interrupted.Load(), runtimeProfileActive.Load())
	}
	assertNoRuntimeProfileFiles(t, dir)
	assertFakeProfileRecovery(t, profilingTestService(t, true))
}
