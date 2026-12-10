package initializerfaults

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ben-wangz/registry-hub-tests/internal/testpod"
)

func TestCallbackProbeRetriesAndRunsNegativeControlOnlyOnRefusal(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	fake := `#!/bin/sh
if [ "$1" = sleep ]; then printf 'sleep:%s\n' "$2" >> "$PROBE_TRACE"; exit 0; fi
for last do :; done
printf '%s\n' "$last" >> "$PROBE_TRACE"
if [ "$last" = control ]; then printf 'Connection refused\n' >&2; exit 1; fi
IFS= read -r status < "$PROBE_RESPONSES"
tail -n +2 "$PROBE_RESPONSES" > "$PROBE_RESPONSES.next"
mv "$PROBE_RESPONSES.next" "$PROBE_RESPONSES"
case "$status" in
    ok) exit 0;;
    refused) printf 'Connection refused\n' >&2;;
    timeout) printf 'Connection timed out\n' >&2;;
esac
exit 1
`
	if err := os.WriteFile(filepath.Join(bin, "busybox"), []byte(fake), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, responses string
		attempts        int
		pass, control   bool
	}{
		{"transient", "refused\ntimeout\nok\n", 3, true, false},
		{"all refused", strings.Repeat("refused\n", 5), 5, false, true},
		{"mixed failures", "timeout\n" + strings.Repeat("refused\n", 4), 5, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			responses, trace := filepath.Join(dir, "responses"), filepath.Join(dir, "trace")
			if err := os.WriteFile(responses, []byte(tc.responses), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PROBE_RESPONSES", responses)
			t.Setenv("PROBE_TRACE", trace)
			out, err := exec.CommandContext(t.Context(), "sh", "-c", callbackProbe, "probe", "target", "control").CombinedOutput()
			if (err == nil) != tc.pass || strings.Contains(string(out), "\nnegative-control-refused\n") != tc.control {
				t.Fatalf("probe output = %s, error = %v", out, err)
			}
			data, err := os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			want := append(slices.Repeat([]string{"target", "sleep:3"}, tc.attempts-1), "target")
			if tc.control {
				want = append(want, "control")
			}
			if got := strings.Fields(string(data)); !slices.Equal(got, want) {
				t.Fatalf("probe calls = %v, want %v", got, want)
			}
		})
	}
}

func TestCallbackConflictDiagnosticRequiresLocalListenerAndClosedControl(t *testing.T) {
	ip := net.IPv4(127, 0, 0, 1)
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: ip})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	target, control := listener.Addr().String(), unusedCallbackAddress(ip)
	if control == "" || control == target {
		t.Fatalf("invalid negative control %q", control)
	}
	exit := testpod.Exit{Code: 1, Logs: "negative control: Connection refused\nnegative-control-refused\n"}
	for _, tc := range []struct {
		target, control string
		want            bool
	}{{target, control, true}, {control, target, false}, {target, target, false}} {
		err := callbackFailure(t.Context(), ip, tc.target, port, tc.control, exit, nil).Error()
		if strings.Contains(err, "callback IP ownership conflict suspected") != tc.want || !strings.HasPrefix(err, "environment:") || !strings.Contains(err, tc.target) {
			t.Fatalf("diagnostic = %q, want conflict hint %v", err, tc.want)
		}
	}
}
