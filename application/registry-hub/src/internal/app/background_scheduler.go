package app

import "context"

type backgroundIdleKey struct{}

func urgentBackgroundKind(ctx context.Context, kind string) bool {
	if idle, _ := ctx.Value(backgroundIdleKey{}).(bool); idle {
		return false
	}
	switch kind {
	case "notify", "wake_root", "quota_wake", "terminal_cleanup", "download_cleanup", "execution", "inventory", "activation_events", objectLeaseWakeDirected:
		return true
	default:
		return false
	}
}
