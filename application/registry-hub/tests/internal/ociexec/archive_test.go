package ociexec

import (
	"archive/tar"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestDockerArchiveReadableBySkopeo(t *testing.T) {
	binary, err := exec.LookPath("skopeo")
	if err != nil {
		t.Skip("local Skopeo is unavailable")
	}
	var rootfs bytes.Buffer
	tw := tar.NewWriter(&rootfs)
	if err := tw.WriteHeader(&tar.Header{Name: "message.txt", Typeflag: tar.TypeReg, Size: 2, Mode: 0600}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("ok")); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := DockerArchive(rootfs.Bytes(), "localhost/registry-hub:test")
	if err != nil {
		t.Fatal(err)
	}
	input := filepath.Join(t.TempDir(), "image.tar")
	if err := os.WriteFile(input, data, 0600); err != nil {
		t.Fatal(err)
	}
	output := t.TempDir()
	cmd := exec.CommandContext(t.Context(), binary, "copy", "docker-archive:"+input, "dir:"+output)
	if data, err = cmd.CombinedOutput(); err != nil {
		t.Fatalf("copy fixture: %v: %s", err, data)
	}
	if _, err := os.Stat(filepath.Join(output, "manifest.json")); err != nil {
		t.Fatal(err)
	}
}
