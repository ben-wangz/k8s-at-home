package initializerfaults

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
	"github.com/ben-wangz/registry-hub-tests/internal/testpod"
)

const callbackProbe = `
probe() {
    LC_ALL=C busybox wget -T 8 --no-check-certificate -O /dev/null "$1" 2>&1
}
refused=0
for attempt in 1 2 3 4 5; do
    if output=$(probe "$1"); then
        printf 'callback attempt %s succeeded\n' "$attempt"
        exit 0
    fi
    printf 'callback attempt %s: %s\n' "$attempt" "$output"
    case "$output" in *'Connection refused'*) refused=$((refused + 1));; esac
    if [ "$attempt" -lt 5 ]; then busybox sleep 3; fi
done
if [ "$refused" -eq 5 ] && [ -n "$2" ]; then
    if output=$(probe "$2"); then
        printf 'negative control unexpectedly connected\n'
    else
        printf 'negative control: %s\n' "$output"
        case "$output" in *'Connection refused'*) printf 'negative-control-refused\n';; esac
    fi
fi
exit 1
`

func checkCallback(ctx context.Context, cluster testpod.Cluster, ip net.IP, listenerPort int) error {
	id, err := testkit.GenerateRunID()
	if err != nil {
		return err
	}
	// The retries and negative control share one Pod and one 75s budget.
	probeCtx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	target := net.JoinHostPort(ip.String(), strconv.Itoa(listenerPort))
	control := unusedCallbackAddress(ip)
	endpoint, controlEndpoint := "https://"+target+"/healthz", ""
	if control != "" {
		controlEndpoint = "https://" + control + "/healthz"
	}
	exit, err := cluster.Run(probeCtx, cluster.Env.Release+"-external-init-"+id, testpod.BusyboxImage, map[string]any{
		"containers": []map[string]any{{"name": "callback", "image": testpod.BusyboxImage,
			"command": []string{"/bin/busybox", "sh", "-c", callbackProbe, "callback", endpoint, controlEndpoint}}},
	})
	if err == nil && exit.Code == 0 {
		return nil
	}
	return callbackFailure(probeCtx, ip, target, listenerPort, control, exit, err)
}

func unusedCallbackAddress(ip net.IP) string {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: ip})
	if err != nil {
		return ""
	}
	address := listener.Addr().String()
	_ = listener.Close()
	return address
}

func callbackFailure(ctx context.Context, ip net.IP, target string, listenerPort int, control string, exit testpod.Exit, runErr error) error {
	message := fmt.Sprintf("environment: develop Pod could not reach mock API at %s (mock listener port %d, probe exit %d)", target, listenerPort, exit.Code)
	if control != "" && strings.Contains("\n"+exit.Logs+"\n", "\nnegative-control-refused\n") &&
		callbackTCPStatus(ctx, target) == nil && errors.Is(callbackTCPStatus(ctx, control), syscall.ECONNREFUSED) {
		message += fmt.Sprintf("; callback IP ownership conflict suspected: another Pod may hold %s (connection refused arrived while the mock API listener was confirmed listening; negative control %s also refused)", ip, control)
	}
	if logs := strings.TrimSpace(exit.Logs); logs != "" {
		message += ": " + logs
	}
	if runErr != nil {
		return fmt.Errorf("%s: %w", message, runErr)
	}
	return errors.New(message)
}

func callbackTCPStatus(ctx context.Context, address string) error {
	dialer := net.Dialer{Timeout: time.Second}
	conn, err := dialer.DialContext(ctx, "tcp4", address)
	if err == nil {
		_ = conn.Close()
	}
	return err
}
