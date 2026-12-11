package upstreamresume

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func TestBackgroundTaskEvidenceUsesDiagnosticPageLimit(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	config := base64.StdEncoding.EncodeToString([]byte(`{"basic":[{"username":"test","password":"fixture-only"}]}`))
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  '-n develop get secret fixture-admin-auth -o json') printf '%%s' '{"kind":"Secret","metadata":{"name":"fixture-admin-auth","uid":"fixture-uid"},"immutable":true,"type":"Opaque","data":{"config.json":"%s"}}' ;;
  '-n develop logs deployment/fixture -c backend --tail=80') printf 'fixture logs' ;;
  *) exit 1 ;;
esac
`, config)
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	const id = "08bf142bd637be21a759dfec170b51a1"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/tasks/"+id+"/dependencies" {
			http.NotFound(w, r)
			return
		}
		if raw := r.URL.Query().Get("limit"); raw != "" {
			if limit, err := strconv.Atoi(raw); err != nil || limit < 1 || limit > 32 {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"errors":[{"code":"UNSUPPORTED"}]}`)
				return
			}
		}
		fmt.Fprint(w, `{"items":[]}`)
	}))
	defer server.Close()
	environment := testkit.CaseContext{Namespace: "develop", Fullname: "fixture", AdminURL: server.URL}
	evidence := backgroundTaskEvidence(t.Context(), environment, map[string]any{"id": id})
	if !strings.Contains(evidence, `dependencies status=200 error=<nil> body={"items":[]}`) || !strings.Contains(evidence, "fixture logs") {
		t.Fatalf("unexpected evidence: %s", evidence)
	}
}
