package upstreamauthtransport

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
)

func validateSecret(data map[string][]byte, release, namespace string) (string, string, string, error) {
	if len(data) != 6 {
		return "", "", "", fmt.Errorf("upstream config Secret must contain three config values and three TLS fixture values")
	}
	if string(data["UPSTREAM_TLS_CERT"]) != string(data["UPSTREAM_TLS_CA_CERT"]) {
		return "", "", "", fmt.Errorf("upstream TLS certificate and CA differ")
	}
	if _, err := tls.X509KeyPair(data["UPSTREAM_TLS_CERT"], data["UPSTREAM_TLS_KEY"]); err != nil {
		return "", "", "", fmt.Errorf("upstream TLS fixture certificate is invalid")
	}
	var auth map[string]authCredential
	if err := json.Unmarshal(data["REGISTRY_HUB_UPSTREAM_AUTH_CONFIG"], &auth); err != nil {
		return "", "", "", fmt.Errorf("upstream auth configuration is invalid")
	}
	credential, ok := auth["docker.io"]
	bearer, bearerOK := auth["ghcr.io"]
	if len(auth) != 2 || !ok || credential.Type != "basic" || credential.Username != "registry-hub-test" || len(credential.Password) < 32 ||
		!bearerOK || bearer.Type != "bearer" || len(bearer.Token) < 32 {
		return "", "", "", fmt.Errorf("upstream auth configuration does not match the test contract")
	}
	var transports map[string]transportRule
	if err := json.Unmarshal(data["REGISTRY_HUB_UPSTREAM_TRANSPORT_CONFIG"], &transports); err != nil {
		return "", "", "", fmt.Errorf("upstream transport configuration is invalid")
	}
	caFile := "/etc/registry-hub/upstream-tls/ca.crt"
	if len(transports) != 6 || !validHTTPRule(transports["docker.io"]) || !validHTTPAndTLSRule(transports["github.com"], caFile) || !validHTTPRule(transports["ghcr.io"]) ||
		!validTLSRule(transports["ghcr.nju.edu.cn"], "") ||
		!validTLSRule(transports["tls.registry-hub.test"], caFile) || !validTLSRule(transports["tls-untrusted.registry-hub.test"], "") {
		return "", "", "", fmt.Errorf("upstream transport configuration does not match the test contract")
	}
	var proxy proxyConfiguration
	if err := json.Unmarshal(data["REGISTRY_HUB_PROXY_CONFIG"], &proxy); err != nil {
		return "", "", "", fmt.Errorf("upstream proxy configuration is invalid")
	}
	proxyURL := "http://" + release + proxySuffix + "." + namespace + ".svc.cluster.local:8080"
	if proxy.Default != "" || len(proxy.Authorities) != 6 || proxy.Authorities["docker.io"] != proxyURL ||
		proxy.Authorities["github.com"] != proxyURL || proxy.Authorities["ghcr.io"] != proxyURL ||
		proxy.Authorities["ghcr.nju.edu.cn"] != proxyURL ||
		proxy.Authorities["tls.registry-hub.test"] != proxyURL || proxy.Authorities["tls-untrusted.registry-hub.test"] != proxyURL {
		return "", "", "", fmt.Errorf("upstream proxy configuration does not match the test contract")
	}
	return credential.Password, bearer.Token, secretFingerprint(data), nil
}

func validHTTPRule(rule transportRule) bool {
	return rule.AllowHTTP && len(rule.Ports) == 1 && rule.Ports[0] == 80
}

func validHTTPAndTLSRule(rule transportRule, caFile string) bool {
	return rule.AllowHTTP && rule.CAFile == caFile && len(rule.Ports) == 2 && rule.Ports[0] == 80 && rule.Ports[1] == 443
}

func validTLSRule(rule transportRule, caFile string) bool {
	return !rule.AllowHTTP && rule.CAFile == caFile && len(rule.Ports) == 1 && rule.Ports[0] == 443
}

func secretFingerprint(data map[string][]byte) string {
	hash := sha256.New()
	keys := make([]string, 0, len(data))
	for key := range data {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		_, _ = hash.Write([]byte(key))
		_, _ = hash.Write([]byte{0})
		_, _ = hash.Write(data[key])
		_, _ = hash.Write([]byte{0})
	}
	return hex.EncodeToString(hash.Sum(nil))
}
