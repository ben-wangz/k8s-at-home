package workqueue

import "context"

type diagnosticTransitionKey struct{}

func withOrdinaryTransition(ctx context.Context) context.Context {
	return context.WithValue(ctx, diagnosticTransitionKey{}, true)
}

func OrdinaryTransition(ctx context.Context) bool {
	ordinary, _ := ctx.Value(diagnosticTransitionKey{}).(bool)
	return ordinary
}
