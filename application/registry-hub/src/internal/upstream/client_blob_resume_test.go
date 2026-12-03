package upstream

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"registry-hub/internal/artifact"
	"registry-hub/internal/config"
	"registry-hub/internal/download"
	"registry-hub/internal/storage/filesystem"
)

func TestBlobResumePreservesIfRangeThroughBearerChallenge(t *testing.T) {
	const (
		authority = "8.8.8.8"
		repo      = "team/image"
		content   = "abcdefgh"
		savedETag = `"blob-v1"`
	)
	digest := artifact.CalculateSHA256([]byte(content))
	path := "/v2/" + repo + "/blobs/" + digest
	for _, test := range []struct {
		name, prefix, etag string
		status             int
	}{
		{name: "matching validator", prefix: content[:4], etag: savedETag, status: http.StatusPartialContent},
		{name: "changed validator", prefix: "wxyz", etag: `"blob-v2"`, status: http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			var resumeRequests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/token":
					_, _ = io.WriteString(w, `{"token":"resume-token"}`)
				case path:
					if r.Header.Get("Range") == "" {
						// Truncate the first response after the prefix to trigger a resume.
						w.Header().Set("ETag", savedETag)
						w.Header().Set("Content-Length", strconv.Itoa(len(content)))
						_, _ = io.WriteString(w, test.prefix)
						return
					}
					resumeRequests.Add(1)
					if r.Header.Get("Range") != "bytes=4-7" || r.Header.Get("If-Range") != savedETag {
						t.Errorf("upstream headers with Authorization %q: Range = %q, If-Range = %q",
							r.Header.Get("Authorization"), r.Header.Get("Range"), r.Header.Get("If-Range"))
					}
					if r.Header.Get("Authorization") != "Bearer resume-token" {
						w.Header().Set("WWW-Authenticate", `Bearer realm="http://`+authority+`/token"`)
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					w.Header().Set("ETag", test.etag)
					http.ServeContent(w, r, "blob", time.Time{}, strings.NewReader(content))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			client, err := New(config.Config{TransportRules: map[string]config.TransportRule{
				authority: {AllowHTTP: true},
			}})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			client.transport.Proxy = nil
			client.transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			}

			store, err := filesystem.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			manager := download.New(store, 32<<20)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var statuses []int
			request := download.Request{
				Identity: authority + "/" + repo, Digest: digest, ExpectedSize: int64(len(content)),
				MaxBytes: 32 << 20, OwnerFence: 1,
				Source: func(ctx context.Context, start, end int64, etag string) (*http.Response, context.CancelFunc, error) {
					if len(statuses) >= 2 {
						return nil, nil, fmt.Errorf("unexpected additional blob request at offset %d", start)
					}
					headers := make(http.Header)
					if start > 0 {
						headers.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
						headers.Set("If-Range", etag)
					}
					attemptCtx, cancelAttempt := context.WithCancel(ctx)
					response, err := client.Do(attemptCtx, authority, repo, http.MethodGet, path, nil, headers)
					if err != nil {
						cancelAttempt()
						return nil, nil, err
					}
					statuses = append(statuses, response.StatusCode)
					return response, cancelAttempt, nil
				},
			}
			if _, err := manager.Fetch(ctx, request); err != nil {
				t.Fatalf("download blob: %v", err)
			}
			if want := []int{http.StatusOK, test.status}; !slices.Equal(statuses, want) {
				t.Errorf("blob response statuses = %v, want %v", statuses, want)
			}
			if got := resumeRequests.Load(); got != 2 {
				t.Errorf("resume requests = %d, want initial request and Bearer retry", got)
			}
			body, _, err := manager.Open(ctx, request.Identity, digest, request.MaxBytes)
			if err != nil {
				t.Fatal(err)
			}
			defer body.Close()
			data, err := io.ReadAll(body)
			if err != nil {
				t.Fatal(err)
			}
			if err := artifact.VerifyDigest(digest, data); err != nil {
				t.Fatalf("verify assembled blob: %v", err)
			}
		})
	}
}
