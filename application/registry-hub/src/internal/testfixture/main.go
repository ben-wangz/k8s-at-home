package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"registry-hub/internal/diagnostics"
	"registry-hub/internal/storage"
	"registry-hub/internal/storage/dbstate"
)

const statePath = "/var/lib/registry-hub-state/state.db"

func main() {
	if len(os.Args) != 3 {
		log.Fatal("usage: state-fixture seed-tasks|seed-events|verify-events VALUE")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if err := run(ctx, os.Args[1], os.Args[2]); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, action, value string) (runErr error) {
	if _, err := os.Stat(statePath); err != nil {
		return fmt.Errorf("find initialized state database: %w", err)
	}
	store, err := dbstate.Open(ctx, "sqlite", statePath, 1)
	if err != nil {
		return err
	}
	defer func() { runErr = errors.Join(runErr, store.Close()) }()
	switch action {
	case "seed-tasks":
		return seedTasks(ctx, store, value)
	case "seed-events", "verify-events":
		from, err := time.Parse(time.RFC3339Nano, value)
		if err != nil {
			return err
		}
		return rangeEvents(ctx, store, from, action == "seed-events")
	default:
		return fmt.Errorf("unknown state fixture action %q", action)
	}
}

func rangeEvents(ctx context.Context, store storage.Store, from time.Time, seed bool) error {
	for i := -1; i < 38; i++ {
		event := diagnostics.Event{
			ID: fmt.Sprintf("range-fixture-%02d", i+1), OccurredAt: from.Add(time.Duration(i)),
		}
		key := diagnostics.EventKey(event)
		if seed {
			if err := putRecord(ctx, store, key, event); err != nil {
				return err
			}
			continue
		}
		_, err := store.Head(ctx, key)
		if (i < 0 && err != nil) || (i >= 0 && !errors.Is(err, storage.ErrNotFound)) {
			return fmt.Errorf("unexpected presence of range event %s: %v", key, err)
		}
	}
	return nil
}

func seedTasks(ctx context.Context, store storage.Store, runID string) error {
	now := time.Now().UTC()
	for n := range 100 {
		reference := fmt.Sprintf("quota-unrelated-%s-%03d", runID, n)
		digest := sha256.Sum256([]byte(reference))
		id := fmt.Sprintf("%x", digest[:16])
		task := map[string]any{
			"schemaVersion": 3, "protocolVersion": 2, "id": id, "roundID": id,
			"kind": "root", "authority": "github.com", "repository": "registry-hub-test/fixture", "reference": reference,
			"phase": "discovery", "status": "failed", "terminalCleanupComplete": true,
			"createdAt": now.Add(-time.Hour), "updatedAt": now.Add(-time.Hour),
			"lastProgressAt": now.Add(-time.Hour), "expiresAt": now.Add(24 * time.Hour),
		}
		if err := putRecord(ctx, store, "tasks/state/"+id+".json", task); err != nil {
			return err
		}
	}
	return nil
}

func putRecord(ctx context.Context, store storage.Store, key string, value any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = store.Put(ctx, key, bytes.NewReader(body), int64(len(body)), storage.PutOptions{IfAbsent: true})
	if errors.Is(err, storage.ErrAlreadyExists) || errors.Is(err, storage.ErrConditionFailed) {
		return nil
	}
	return err
}
