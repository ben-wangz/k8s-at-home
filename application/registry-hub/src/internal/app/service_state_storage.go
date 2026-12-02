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

func openObjectStore(ctx context.Context, cfg config.Config) (storage.Store, error) {
	switch cfg.StorageBackend {
	case "filesystem":
		return filesystem.New(cfg.FilesystemRoot)
	case "s3":
		return s3store.New(ctx, cfg.S3)
	default:
		return nil, errors.New("unsupported storage backend")
	}
}

func openServiceStore(ctx context.Context, cfg config.Config) (*splitstore.Store, error) {
	payload, err := openObjectStore(ctx, cfg)
	if err != nil {
		return nil, err
	}
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	state, err := openStateDatabase(bounded, cfg.State)
	if err != nil {
		_ = payload.Close()
		return nil, err
	}
	binding := stateBinding(cfg)
	err = state.CheckBinding(bounded, binding)
	initialize := errors.Is(err, storage.ErrNotFound)
	if cfg.State.EphemeralBackendStorage && initialize {
		_, err = loadCursorKey(bounded, state)
		if err == nil {
			err = state.Bind(bounded, binding, cursorKeyPath)
		}
	} else if !cfg.State.EphemeralBackendStorage && (err == nil || initialize) {
		err = bindStateDatabase(bounded, state, payload, binding, initialize)
	}
	if err != nil {
		_ = state.Close()
		_ = payload.Close()
		return nil, err
	}
	return splitstore.New(state, payload), nil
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
