package testkit

import (
	"strings"
	"testing"
	"testing/fstest"
)

func TestLoadDefinitionCapabilityValidation(t *testing.T) {
	for _, tc := range []struct{ json, wantError string }{
		{`["container-client", "pod-callback"]`, ""},
		{`["container-clinet"]`, "unknown required capability"},
		{`["container-client", "container-client"]`, "duplicate required capability"},
	} {
		data := []byte(`{"id":"test", "description":"case", "requires":` + tc.json + `,"timeoutSeconds":10,"preconditions":["a"],"assertions":["b"],"outputs":["c"],"requirements":["d"]}`)
		got, _, err := LoadDefinition(fstest.MapFS{"case.json": {Data: data}}, "test")
		if tc.wantError == "" {
			if err != nil || len(got.Requires) != 2 {
				t.Fatalf("LoadDefinition = %+v, %v", got, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.wantError) {
			t.Errorf("requires %s: %v, expected %q", tc.json, err, tc.wantError)
		}
	}
}
