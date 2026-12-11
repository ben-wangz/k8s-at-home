package environment

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEnsureReleaseResourcesGoneRechecksPods(t *testing.T) {
	for _, tc := range []struct {
		name       string
		persistent bool
	}{
		{name: "pod disappears after Helm uninstall"},
		{name: "pod persists until cleanup deadline", persistent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			trace := filepath.Join(dir, "queries")
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("RH_TEST_POD_TRACE", trace)
			t.Setenv("RH_TEST_POD_PERSISTS", "")
			if tc.persistent {
				t.Setenv("RH_TEST_POD_PERSISTS", "true")
			}
			const kubectl = `#!/bin/sh
set -eu
[ "$1 $2 $3" = '-n develop get' ]
[ "$5 $6 $7 $8" = '-l app.kubernetes.io/instance=rh-emptydir-test-run -o json' ]
if [ "$4" = pods ] && { [ ! -f "$RH_TEST_POD_TRACE" ] || [ "$RH_TEST_POD_PERSISTS" = true ]; }; then
  printf '%s' '{"items":[{"metadata":{"name":"registry-pod","uid":"pod-uid"}}]}'
else
  printf '%s' '{"items":[]}'
fi
printf '%s\n' "$4" >> "$RH_TEST_POD_TRACE"
`
			if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(kubectl), 0o700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			err := (Environment{}).ensureReleaseResourcesGone(ctx, "rh-emptydir-test-run")
			if tc.persistent {
				if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "last observed Pod: registry-pod") {
					t.Fatalf("cleanup returned %v, want cleanup deadline with the last Pod name", err)
				}
			} else if err != nil {
				t.Fatalf("cleanup failed despite the Pod disappearing: %v", err)
			}
			data, err := os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			if queries := string(data); !strings.HasPrefix(queries, "pods\npods\n") || (!tc.persistent && !strings.HasSuffix(queries, "networkpolicies\n")) {
				t.Fatalf("unexpected cleanup verification sequence: %s", queries)
			}
		})
	}
}
