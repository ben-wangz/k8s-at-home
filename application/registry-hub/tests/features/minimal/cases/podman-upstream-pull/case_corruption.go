package podmanpull

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/ociexec"
)

const corruptRegistryManifestType = "application/vnd.docker.distribution.manifest.v2+json"

type corruptRegistryDescriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int    `json:"size"`
}

type corruptRegistryFixture struct {
	manifestDigest string
	manifest       []byte
	configDigest   string
	config         []byte
	layerDigest    string
	layer          []byte
	corruptLayer   []byte
}

var zeroTime = time.Unix(0, 0).UTC()

func verifyCorruptLayerRejection(ctx context.Context, ip net.IP, pull func(context.Context, string) ([]byte, error)) error {
	fixture, err := newCorruptRegistryFixture()
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort(ip.String(), "0"))
	if err != nil {
		return err
	}
	server := &http.Server{Handler: http.HandlerFunc(fixture.serveHTTP), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	reference := listener.Addr().String() + "/"
	manifest, err := pull(ctx, reference+"healthy:latest")
	if err != nil {
		return fmt.Errorf("environment or OCI client: control pull from the runner fixture failed: %w", err)
	}
	if contentDigest(manifest) != fixture.manifestDigest {
		return fmt.Errorf("control pull returned an unexpected manifest digest")
	}
	_, err = pull(ctx, reference+"corrupt:latest")
	if err == nil {
		return fmt.Errorf("Skopeo accepted a blob despite its digest mismatch")
	}
	var copyErr *ociexec.CopyError
	if !errors.As(err, &copyErr) || !strings.Contains(copyErr.Stderr, fixture.layerDigest) || !strings.Contains(strings.ToLower(copyErr.Stderr), "digest") {
		return fmt.Errorf("corrupt pull failed without reporting the expected blob digest %s: %w", fixture.layerDigest, err)
	}
	return nil
}

func newCorruptRegistryFixture() (corruptRegistryFixture, error) {
	layer, diffID, err := gzipLayer("verified-layer-content")
	if err != nil {
		return corruptRegistryFixture{}, err
	}
	corruptLayer, _, err := gzipLayer("verified-layer-contenx")
	if err != nil {
		return corruptRegistryFixture{}, err
	}
	if len(corruptLayer) != len(layer) {
		return corruptRegistryFixture{}, fmt.Errorf("corrupt fixture layer size %d differs from declared size %d", len(corruptLayer), len(layer))
	}
	config, err := json.Marshal(map[string]any{
		"architecture": "amd64", "os": "linux",
		"rootfs":  map[string]any{"type": "layers", "diff_ids": []string{diffID}},
		"history": []any{map[string]any{"created_by": "registry-hub-corruption-fixture"}},
	})
	if err != nil {
		return corruptRegistryFixture{}, err
	}
	fixture := corruptRegistryFixture{layer: layer, corruptLayer: corruptLayer, config: config, layerDigest: contentDigest(layer), configDigest: contentDigest(config)}
	manifest, err := json.Marshal(map[string]any{
		"schemaVersion": 2, "mediaType": corruptRegistryManifestType,
		"config": corruptRegistryDescriptor{MediaType: "application/vnd.docker.container.image.v1+json", Digest: fixture.configDigest, Size: len(config)},
		"layers": []corruptRegistryDescriptor{{MediaType: "application/vnd.docker.image.rootfs.diff.tar.gzip", Digest: fixture.layerDigest, Size: len(layer)}},
	})
	if err != nil {
		return corruptRegistryFixture{}, err
	}
	fixture.manifest = manifest
	fixture.manifestDigest = contentDigest(manifest)
	return fixture, nil
}

func gzipLayer(content string) ([]byte, string, error) {
	var layer bytes.Buffer
	compressor, err := gzip.NewWriterLevel(&layer, gzip.NoCompression)
	if err != nil {
		return nil, "", err
	}
	compressor.Header.ModTime = zeroTime
	archive := tar.NewWriter(compressor)
	header := &tar.Header{Name: "payload.txt", Mode: 0600, Size: int64(len(content)), Typeflag: tar.TypeReg}
	if err := archive.WriteHeader(header); err != nil {
		return nil, "", err
	}
	if _, err := io.WriteString(archive, content); err != nil {
		return nil, "", err
	}
	if err := archive.Close(); err != nil {
		return nil, "", err
	}
	if err := compressor.Close(); err != nil {
		return nil, "", err
	}
	return layer.Bytes(), contentDigest(tarLayerBytes(content)), nil
}

func tarLayerBytes(content string) []byte {
	var layer bytes.Buffer
	archive := tar.NewWriter(&layer)
	_ = archive.WriteHeader(&tar.Header{Name: "payload.txt", Mode: 0600, Size: int64(len(content)), Typeflag: tar.TypeReg})
	_, _ = io.WriteString(archive, content)
	_ = archive.Close()
	return layer.Bytes()
}

func contentDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (f corruptRegistryFixture) serveHTTP(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
	if request.URL.Path == "/v2/" {
		writer.WriteHeader(http.StatusOK)
		return
	}
	resource := strings.TrimPrefix(request.URL.Path, "/v2/")
	repository, path, _ := strings.Cut(resource, "/")
	if repository != "healthy" && repository != "corrupt" {
		http.NotFound(writer, request)
		return
	}
	switch {
	case path == "manifests/latest":
		writeRegistryFixtureObject(writer, request, corruptRegistryManifestType, f.manifestDigest, f.manifest)
	case path == "blobs/"+f.configDigest:
		writeRegistryFixtureObject(writer, request, "application/octet-stream", f.configDigest, f.config)
	case path == "blobs/"+f.layerDigest:
		layer := f.layer
		if repository == "corrupt" {
			layer = f.corruptLayer
		}
		writeRegistryFixtureObject(writer, request, "application/octet-stream", f.layerDigest, layer)
	default:
		http.NotFound(writer, request)
	}
}

func writeRegistryFixtureObject(writer http.ResponseWriter, request *http.Request, mediaType, digest string, body []byte) {
	writer.Header().Set("Content-Type", mediaType)
	writer.Header().Set("Content-Length", fmt.Sprint(len(body)))
	writer.Header().Set("Docker-Content-Digest", digest)
	writer.WriteHeader(http.StatusOK)
	if request.Method != http.MethodHead {
		_, _ = writer.Write(body)
	}
}
