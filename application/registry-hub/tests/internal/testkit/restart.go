package testkit

import "context"

func RestartDeployment(ctx context.Context, namespace, name string) error {
	if _, err := Command(ctx, "kubectl", "-n", namespace, "rollout", "restart", "deployment/"+name); err != nil {
		return err
	}
	_, err := Command(ctx, "kubectl", "-n", namespace, "rollout", "status", "deployment/"+name, "--timeout=5m")
	return err
}
