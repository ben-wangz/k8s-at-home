package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"runtime/pprof"
	"runtime/trace"
	"strconv"
	"sync/atomic"
	"time"
)

const maxRuntimeProfileBytes = 64 << 20

var runtimeProfileActive atomic.Bool

type runtimeProfile struct {
	filename string
	start    func(io.Writer) error
	stop     func()
}

func (s *Service) runtimeProfileFor(request *http.Request) (runtimeProfile, bool) {
	if s.cfg.Diagnostics.Profiling.Enabled && request.Method == http.MethodGet {
		switch request.URL.EscapedPath() {
		case "/debug/pprof/trace":
			return runtimeProfile{"registry-hub.trace", trace.Start, trace.Stop}, true
		case "/debug/pprof/profile":
			return runtimeProfile{"registry-hub.cpu.pprof", pprof.StartCPUProfile, pprof.StopCPUProfile}, true
		}
	}
	return runtimeProfile{}, false
}

func hasRuntimeProfileBody(writer http.ResponseWriter, request *http.Request) bool {
	if request.ContentLength == 0 && (request.Body == nil || request.Body == http.NoBody) {
		return false
	}
	if request.ProtoMajor == 1 {
		// Skip HTTP/1's pre-response body drain and bound reads during connection cleanup.
		writer.Header().Set("Connection", "close")
		_ = http.NewResponseController(writer).SetReadDeadline(time.Now())
	}
	return true
}

func (s *Service) serveRuntimeProfile(writer http.ResponseWriter, request *http.Request, profile runtimeProfile, maxBytes int64) {
	if request.URL.RawQuery != "" {
		writeAdminError(writer, http.StatusBadRequest, "UNSUPPORTED", "profiling query parameters are not supported")
		return
	}
	if !runtimeProfileActive.CompareAndSwap(false, true) {
		writeAdminError(writer, http.StatusConflict, "PROFILING_ACTIVE", "runtime profiling is already active")
		return
	}
	defer runtimeProfileActive.Store(false)

	ctx, cancel := context.WithCancel(request.Context())
	defer cancel()
	if s.ctx != nil {
		stopShutdown := context.AfterFunc(s.ctx, cancel)
		defer stopShutdown()
		if s.ctx.Err() != nil {
			cancel()
		}
	}
	file, err := captureRuntimeProfile(ctx, profile, s.cfg.Diagnostics.Profiling.Duration, maxBytes)
	if file != nil {
		defer removeRuntimeProfile(file)
	}
	if ctx.Err() != nil {
		if request.Context().Err() == nil {
			writeAdminError(writer, http.StatusServiceUnavailable, "UNAVAILABLE", "service is shutting down")
		}
		return
	}
	if err != nil {
		s.logger.Warn("runtime profiling failed", "profile", profile.filename, "error", err)
		writeRuntimeProfileError(writer, err)
		return
	}
	serveRuntimeProfileFile(ctx, writer, profile.filename, file)
}

func writeRuntimeProfileError(writer http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errRuntimeProfileTooLarge):
		writeAdminError(writer, http.StatusInternalServerError, "PROFILING_TOO_LARGE", "runtime profile exceeded the 64 MiB limit")
	case errors.Is(err, errRuntimeProfileWrite):
		writeAdminError(writer, http.StatusInternalServerError, "PROFILING_WRITE_FAILED", "runtime profile could not be written to temporary storage")
	default:
		writeAdminError(writer, http.StatusInternalServerError, "UNAVAILABLE", "runtime profiling failed")
	}
}

func serveRuntimeProfileFile(ctx context.Context, writer http.ResponseWriter, filename string, file *os.File) {
	info, err := file.Stat()
	if err != nil {
		writeAdminError(writer, http.StatusInternalServerError, "UNAVAILABLE", "runtime profile could not be read")
		return
	}
	controller := http.NewResponseController(writer)
	if err := controller.SetWriteDeadline(time.Now().Add(time.Minute)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		writeAdminError(writer, http.StatusInternalServerError, "UNAVAILABLE", "runtime profile could not be served")
		return
	}
	interrupted := make(chan struct{})
	stopInterrupt := context.AfterFunc(ctx, func() {
		_ = controller.SetWriteDeadline(time.Now())
		close(interrupted)
	})
	defer func() {
		// Do not let the cancellation callback touch the connection after the handler returns.
		if !stopInterrupt() {
			<-interrupted
		}
	}()
	writer.Header().Set("Content-Type", "application/octet-stream")
	writer.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	writer.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	if _, err := io.Copy(writer, file); err == nil {
		_ = controller.Flush()
	}
}
