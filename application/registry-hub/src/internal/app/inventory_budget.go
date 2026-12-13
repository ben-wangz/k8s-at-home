package app

import (
	"context"
	"sync/atomic"
	"time"
)

type inventoryBudgetKey struct{}

type inventoryBudget struct {
	operations             atomic.Uint64
	assemblyCheckpointTime time.Duration
}

func (b *inventoryBudget) exhausted(batchSize int) bool {
	return b.operations.Load() >= uint64(max(32, batchSize*8))
}

func (b *inventoryBudget) assemblyCheckpointReserve(timeout time.Duration) time.Duration {
	return max(inventoryCheckpointReserve(timeout), b.assemblyCheckpointTime)
}

func inventoryCheckpointReserve(timeout time.Duration) time.Duration {
	return min(5*time.Second, timeout/4)
}

func inventoryHasTime(ctx context.Context, needed time.Duration) bool {
	deadline, ok := ctx.Deadline()
	return !ok || time.Until(deadline) >= needed
}

type inventoryBatchProgress struct {
	StartedAt         time.Time `json:"startedAt"`
	Steps             uint64    `json:"steps"`
	StorageOperations uint64    `json:"storageOperationsBeforeCheckpoint"`
}

func inventoryBudgetContext(ctx context.Context) (context.Context, *inventoryBudget) {
	if budget, ok := ctx.Value(inventoryBudgetKey{}).(*inventoryBudget); ok {
		return ctx, budget
	}
	budget := &inventoryBudget{}
	return context.WithValue(ctx, inventoryBudgetKey{}, budget), budget
}
