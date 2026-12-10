package upstreamauthtransport

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestResolveProxyManifest(t *testing.T) {
	tag := proxyRepository + ":source-sample"
	digest := "sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		status          int
		digest, wantErr string
	}{
		{200, digest, ""}, {404, "", "source-sample is missing"}, {200, "sha256:bad", "invalid manifest digest"}, {401, "", "HTTP 401"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodHead || !strings.Contains(r.Header.Get("Accept"), "application/vnd.oci.image.manifest.v1+json") {
				t.Error("expected manifest HEAD with OCI negotiation")
			}
			w.Header().Set("Docker-Content-Digest", tc.digest)
			w.WriteHeader(tc.status)
		}))
		image, err := resolveProxyManifest(t.Context(), server.Client(), server.URL, tag)
		server.Close()
		if tc.wantErr == "" {
			if err != nil || image != proxyRepository+"@"+digest {
				t.Errorf("resolve = %q, %v", image, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("resolve error = %v, expected %q", err, tc.wantErr)
		}
	}
}
