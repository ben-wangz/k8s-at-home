package testpod

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func CallbackIP() (net.IP, error) {
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	override := strings.TrimSpace(os.Getenv("REGISTRY_HUB_TEST_CALLBACK_IP"))
	var choices []net.IP
	for _, address := range addresses {
		ip, _, err := net.ParseCIDR(address.String())
		if err != nil || ip.To4() == nil || !ip.IsGlobalUnicast() {
			continue
		}
		if override == ip.String() {
			return ip, nil
		}
		choices = append(choices, ip)
	}
	if override == "" && len(choices) == 1 {
		return choices[0], nil
	}
	return nil, fmt.Errorf("environment: cannot determine the runner Pod IPv4 address; set REGISTRY_HUB_TEST_CALLBACK_IP to its local IPv4 address")
}

type Exit struct {
	Code int
	Logs string
}

func (c Cluster) Run(ctx context.Context, name, image string, spec map[string]any) (exit Exit, runErr error) {
	dir := filepath.Join(c.Env.OutputDir, name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return exit, err
	}
	spec["restartPolicy"], spec["automountServiceAccountToken"], spec["enableServiceLinks"] = "Never", false, false
	spec["activeDeadlineSeconds"] = 100
	spec["terminationGracePeriodSeconds"] = TerminationGraceSeconds
	data, err := json.Marshal(map[string]any{"apiVersion": "v1", "metadata": c.Metadata(name), "spec": spec})
	if err != nil {
		return exit, err
	}
	result, err := c.Call(ctx, nil, "run", name, "--image="+image, "--restart=Never", "--override-type=merge", "--overrides="+string(data))
	if err != nil {
		return exit, Error("create Pod "+name, result, err)
	}
	defer func() {
		if runErr != nil || exit.Code != 0 {
			runErr = errors.Join(runErr, c.Capture(ctx, name, dir, nil))
		}
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), 18*time.Second)
		defer cancel()
		runErr = errors.Join(runErr, c.Delete(clean, "pod", name))
	}()
	if err := c.awaitExit(ctx, name, &exit); err != nil {
		return exit, err
	}
	result, err = c.Call(ctx, nil, "logs", name)
	if err != nil {
		return exit, Error("read Pod logs", result, err)
	}
	exit.Logs = string(result.Stdout)
	if err := os.WriteFile(filepath.Join(dir, "initialize.log"), result.Stdout, 0600); err != nil {
		return exit, err
	}
	return exit, nil
}

func (c Cluster) awaitExit(ctx context.Context, name string, exit *Exit) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		pod, err := c.Pod(ctx, name)
		if err != nil {
			return err
		}
		if pod == nil {
			return fmt.Errorf("Pod %s disappeared", name)
		}
		status := testkit.Map(pod["status"])
		statuses := testkit.Slice(status["containerStatuses"])
		if len(statuses) > 0 {
			state := testkit.Map(testkit.Map(statuses[0])["state"])
			if terminated := testkit.Map(state["terminated"]); len(terminated) > 0 {
				if code, ok := terminated["exitCode"].(float64); ok {
					exit.Code = int(code)
					return nil
				}
			}
			reason := testkit.String(testkit.Map(state["waiting"])["reason"])
			switch reason {
			case "ErrImagePull", "ImagePullBackOff", "InvalidImageName", "CreateContainerConfigError":
				return fmt.Errorf("Pod %s cannot start: %s", name, reason)
			}
		}
		if status["phase"] == "Failed" {
			return fmt.Errorf("Pod %s failed before container exit: %v", name, status["reason"])
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for Pod %s: %w", name, ctx.Err())
		case <-ticker.C:
		}
	}
}
