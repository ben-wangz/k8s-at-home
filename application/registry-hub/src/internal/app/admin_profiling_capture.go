package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

var (
	errRuntimeProfileTooLarge = errors.New("runtime profile exceeds size limit")
	errRuntimeProfileWrite    = errors.New("write runtime profile")
)

func captureRuntimeProfile(ctx context.Context, profile runtimeProfile, duration time.Duration, maxBytes int64) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Keep runtime writes independent of the HTTP connection and publish only a complete file.
	file, err := os.CreateTemp("", "registry-hub-profile-*")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errRuntimeProfileWrite, err)
	}
	if err := profile.collect(ctx, file, duration, maxBytes); err != nil {
		removeRuntimeProfile(file)
		return nil, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		removeRuntimeProfile(file)
		return nil, err
	}
	return file, nil
}

func (p runtimeProfile) collect(ctx context.Context, destination io.Writer, duration time.Duration, maxBytes int64) error {
	output := &runtimeProfileOutput{destination: destination, remaining: maxBytes, failed: make(chan struct{})}
	if err := p.start(output); err != nil {
		return err
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-output.failed:
	case <-timer.C:
	}
	// Stop flushes the collector and can itself write to output. Only the handler may call it.
	p.stop()
	if err := ctx.Err(); err != nil {
		return err
	}
	return output.err()
}

func removeRuntimeProfile(file *os.File) {
	_ = file.Close()
	_ = os.Remove(file.Name())
}

type runtimeProfileOutput struct {
	mu          sync.Mutex
	destination io.Writer
	remaining   int64
	failed      chan struct{}
	writeErr    error
}

func (w *runtimeProfileOutput) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	if int64(len(data)) > w.remaining {
		w.writeErr = errRuntimeProfileTooLarge
		close(w.failed)
		return 0, w.writeErr
	}
	count, err := w.destination.Write(data)
	w.remaining -= int64(count)
	if err == nil && count != len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		w.writeErr = fmt.Errorf("%w: %w", errRuntimeProfileWrite, err)
		close(w.failed)
	}
	return count, w.writeErr
}

func (w *runtimeProfileOutput) err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.writeErr
}
