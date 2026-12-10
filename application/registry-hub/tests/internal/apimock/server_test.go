package apimock

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"testing"
)

func TestMockAPICallbackUsesAdvertisedIPAndBearerToken(t *testing.T) {
	ip := net.ParseIP("127.0.0.1")
	server, err := New(ip, "")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	files := server.ServiceAccountFiles()
	ca := x509.NewCertPool()
	if !ca.AppendCertsFromPEM(files["ca.crt"]) {
		t.Fatal("invalid mock CA")
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: ca}}}
	defer client.CloseIdleConnections()
	endpoint := fmt.Sprintf("https://%s:%d", ip, server.Port)
	for _, tc := range []struct {
		path string
		want int
	}{{"/healthz", 200}, {"/api/v1/namespaces/develop/secrets/fixture", 401}} {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != tc.want {
			t.Errorf("%s: HTTP %d, want %d", tc.path, response.StatusCode, tc.want)
		}
	}
	if len(files["token"]) < 32 {
		t.Fatal("expected per-server synthetic token")
	}
	if certificate, _, err := serverCertificate(net.ParseIP("10.42.5.239")); err != nil {
		t.Fatal(err)
	} else if leaf, err := x509.ParseCertificate(certificate.Certificate[0]); err != nil {
		t.Fatal(err)
	} else if err := leaf.VerifyHostname("10.42.5.239"); err != nil {
		t.Fatal(err)
	}
}
