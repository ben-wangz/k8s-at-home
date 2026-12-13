package app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRuntimeProfilingDownloads(t *testing.T) {
	const child = "REGISTRY_HUB_TEST_PROFILE_CHILD"
	if os.Getenv(child) != "1" {
		// Keep the endpoint collectors independent of test-binary -test.trace and -test.cpuprofile.
		ctx, cancel := context.WithTimeout(t.Context(), 110*time.Second)
		defer cancel()
		command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRuntimeProfilingDownloads$", "-test.v")
		command.Env = append(os.Environ(), child+"=1")
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("profile download subprocess: %v\n%s", err, output)
		}
		t.Logf("download subprocess:\n%s", output)
		return
	}
	service := profilingTestService(t, true)
	if os.Getenv("REGISTRY_HUB_TEST_PROFILE_MAX_DURATION") == "1" {
		service.cfg.Diagnostics.Profiling.Duration = 30 * time.Second
	}
	server := httptest.NewServer(service.AdminHandler())
	defer server.Close()
	client := server.Client()
	client.Timeout = service.cfg.Diagnostics.Profiling.Duration + 10*time.Second
	for _, item := range []struct{ route, filename string }{
		{"trace", "registry-hub.trace"},
		{"profile", "registry-hub.cpu.pprof"},
	} {
		t.Run(item.route, func(t *testing.T) {
			r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/debug/pprof/"+item.route, nil)
			if err != nil {
				t.Fatal(err)
			}
			if item.route == "trace" {
				r.SetBasicAuth("operator", "operator-test")
			} else {
				r.Header.Set("Authorization", "Bearer bearer-test")
			}
			start := time.Now()
			response, err := client.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			if response.StatusCode != http.StatusOK || len(body) == 0 || time.Since(start) < service.cfg.Diagnostics.Profiling.Duration {
				t.Fatalf("profile response: status=%d size=%d elapsed=%s", response.StatusCode, len(body), time.Since(start))
			}
			for name, want := range map[string]string{
				"Content-Type":        "application/octet-stream",
				"Content-Disposition": `attachment; filename="` + item.filename + `"`,
				"Content-Length":      strconv.Itoa(len(body)),
				"Cache-Control":       "no-store",
			} {
				if got := response.Header.Get(name); got != want {
					t.Errorf("%s = %q, want %q", name, got, want)
				}
			}
			t.Logf("downloaded %s (%d bytes) in %s", item.filename, len(body), time.Since(start))
			verifyRuntimeProfile(t, item.filename, body)
		})
	}
}

func TestRuntimeProfilingRejectsGetWithBody(t *testing.T) {
	server := httptest.NewServer(profilingTestService(t, true).AdminHandler())
	defer server.Close()
	client := server.Client()
	client.Timeout = 5 * time.Second
	for _, path := range []string{"/debug/pprof/trace", "/debug/pprof/profile"} {
		t.Run(path, func(t *testing.T) {
			request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+path, strings.NewReader("body"))
			if err != nil {
				t.Fatal(err)
			}
			request.SetBasicAuth("operator", "operator-test")
			response, err := client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			if response.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "must not have a body") || !response.Close || runtimeProfileActive.Load() {
				t.Fatalf("body rejection returned status=%d close=%t body=%q slot active=%t", response.StatusCode, response.Close, body, runtimeProfileActive.Load())
			}
		})
	}
}

func verifyRuntimeProfile(t *testing.T, name string, body []byte) {
	t.Helper()
	directory := t.TempDir()
	path := filepath.Join(directory, name)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if strings.HasSuffix(name, ".trace") {
		for _, kind := range []string{"sched", "sync", "net"} {
			converted := exec.CommandContext(ctx, "go", "tool", "trace", "-pprof="+kind, path)
			output, err := converted.Output()
			if err != nil {
				t.Fatalf("%s failed: %v", converted, err)
			}
			outPath := filepath.Join(directory, kind+".pprof")
			if err := os.WriteFile(outPath, output, 0o600); err != nil {
				t.Fatal(err)
			}
			checkRuntimePprof(t, ctx, outPath)
		}
		return
	}
	checkRuntimePprof(t, ctx, path)
}

func checkRuntimePprof(t *testing.T, ctx context.Context, path string) {
	t.Helper()
	if output, err := exec.CommandContext(ctx, "go", "tool", "pprof", "-top", "-cum", path).CombinedOutput(); err != nil {
		t.Fatalf("go tool pprof could not parse %s: %v\n%s", path, err, output)
	}
}
