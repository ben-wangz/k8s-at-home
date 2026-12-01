package app

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"registry-hub/internal/config"
	"registry-hub/internal/inventory"
	"registry-hub/internal/storage"
	"registry-hub/internal/storage/dbstate"
	"registry-hub/internal/storage/filesystem"
	"registry-hub/internal/storage/s3store"
	"registry-hub/internal/storage/splitstore"
)

const cursorKeyPath = "system/referrers/cursor-key"

func openObjectStore(ctx context.Context, cfg config.Config, readOnly bool) (storage.Store, error) {
	switch cfg.StorageBackend {
	case "filesystem":
		if readOnly {
			return filesystem.OpenReadOnly(cfg.FilesystemRoot)
		}
		return filesystem.New(cfg.FilesystemRoot)
	case "s3":
		if readOnly {
			return s3store.NewReadOnly(ctx, cfg.S3)
		}
		return s3store.New(ctx, cfg.S3)
	default:
		return nil, errors.New("unsupported storage backend")
	}
}

func openServiceStore(ctx context.Context, cfg config.Config) (storage.Store, error) {
	payload, err := openObjectStore(ctx, cfg, false)
	if err != nil {
		return nil, err
	}
	if cfg.State.Backend == "" || cfg.State.Backend == "legacy" {
		return payload, nil
	}
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	state, err := openStateDatabase(bounded, cfg.State)
	if err != nil {
		_ = payload.Close()
		return nil, err
	}
	binding := stateBinding(cfg)
	phase, err := state.Activation(bounded, binding)
	if errors.Is(err, storage.ErrNotFound) && cfg.State.Bootstrap == "fresh" {
		err = bindFreshState(bounded, state, payload, binding, true)
		phase = "fresh"
	} else if err == nil && phase == "fresh" && cfg.State.Bootstrap == "fresh" {
		err = bindFreshState(bounded, state, payload, binding, false)
	}
	if err == nil && phase == "imported" {
		_, err = state.Head(bounded, cursorKeyPath)
	}
	if err != nil || phase != cfg.State.Bootstrap {
		_ = state.Close()
		_ = payload.Close()
		if err == nil || errors.Is(err, storage.ErrNotFound) {
			err = errors.New("state database activation does not match configuration")
		}
		return nil, err
	}
	return splitstore.New(state, payload, phase == "imported" && cfg.StorageBackend == "s3"), nil
}

func openStateDatabase(ctx context.Context, cfg config.StateStorage) (*dbstate.Store, error) {
	address := cfg.SQLitePath
	if cfg.Backend == "postgres" {
		address = cfg.PostgresDSN
	}
	return dbstate.Open(ctx, cfg.Backend, address, cfg.PostgresMaxConnections)
}

func stateBinding(cfg config.Config) string {
	if cfg.StorageBackend == "s3" {
		return inventory.ID("s3", strings.TrimRight(cfg.S3.Endpoint, "/"), cfg.S3.Bucket, strings.Trim(cfg.S3.Prefix, "/"))
	}
	root := filepath.Clean(cfg.FilesystemRoot)
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	return inventory.ID("filesystem", root)
}

func MigrateState(ctx context.Context, cfg config.Config) (dbstate.ImportResult, error) {
	if cfg.State.Bootstrap != "imported" {
		return dbstate.ImportResult{}, errors.New("migrate-state requires imported state bootstrap")
	}
	source, err := openObjectStore(ctx, cfg, true)
	if err != nil {
		return dbstate.ImportResult{}, err
	}
	defer source.Close()
	if _, err := source.Head(ctx, cursorKeyPath); err != nil {
		return dbstate.ImportResult{}, errors.New("legacy state identity could not be read")
	}
	state, err := openStateDatabase(ctx, cfg.State)
	if err != nil {
		return dbstate.ImportResult{}, err
	}
	defer state.Close()
	return state.Import(ctx, source, stateBinding(cfg), func(key string) bool {
		return key != stateBindingKey && !splitstore.IsPayload(key)
	})
}
