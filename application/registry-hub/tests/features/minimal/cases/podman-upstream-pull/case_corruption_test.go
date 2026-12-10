package podmanpull

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/ociexec"
)

func TestSkopeoRejectsValidlyEncodedBlobWithWrongDigest(t *testing.T) {
	binary, err := exec.LookPath("skopeo")
	if err != nil {
		t.Skip("local Skopeo is unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pull := func(ctx context.Context, reference string) ([]byte, error) {
		dir := t.TempDir()
		output, err := exec.CommandContext(ctx, binary, "copy", "--src-tls-verify=false", "--preserve-digests", "docker://"+reference, "dir:"+dir).CombinedOutput()
		if err != nil {
			return nil, &ociexec.CopyError{Err: err, Stderr: string(output)}
		}
		manifest, err := os.ReadFile(dir + "/manifest.json")
		if err != nil {
			return nil, fmt.Errorf("read copied manifest: %w", err)
		}
		return manifest, nil
	}
	if err := verifyCorruptLayerRejection(ctx, net.ParseIP("127.0.0.1"), pull); err != nil {
		t.Fatal(err)
	}
}
