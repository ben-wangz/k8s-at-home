package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"

	"registry-hub/internal/storage"
	"registry-hub/internal/storage/dbstate"
)

const stateBindingKey = "system/state-database-binding"

func bindFreshState(ctx context.Context, state *dbstate.Store, payload storage.Store, binding string, initialize bool) error {
	witness, err := readStateBinding(ctx, payload)
	if err != nil {
		return err
	}
	if initialize && witness == "" {
		if _, err := payload.Head(ctx, cursorKeyPath); err == nil {
			return errors.New("existing legacy state requires migrate-state")
		} else if !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		entries, next, err := storage.Scan(ctx, payload, "", "", 1)
		if err != nil {
			return err
		}
		if len(entries) != 0 || next != "" {
			return errors.New("fresh state bootstrap requires an empty payload namespace")
		}
	}
	if initialize {
		entries, _, err := state.List(ctx, "", "", 2)
		if err != nil {
			return err
		}
		if len(entries) > 1 || len(entries) == 1 && entries[0].Key != cursorKeyPath {
			return errors.New("fresh state database contains existing rows")
		}
	}
	if witness != "" {
		if _, err := state.Head(ctx, cursorKeyPath); errors.Is(err, storage.ErrNotFound) {
			return errors.New("fresh state database is missing for an initialized payload namespace")
		} else if err != nil {
			return err
		}
	}
	key, err := loadCursorKey(ctx, state)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(key)
	expected := hex.EncodeToString(digest[:])
	if witness == "" {
		if err := saveStateBinding(ctx, payload, expected); err != nil {
			return err
		}
	} else if witness != expected {
		return errors.New("fresh state database does not match the initialized payload namespace")
	}
	if initialize {
		return state.ActivateFresh(ctx, binding, cursorKeyPath)
	}
	return nil
}

func readStateBinding(ctx context.Context, payload storage.Store) (string, error) {
	object, err := payload.Get(ctx, stateBindingKey)
	if errors.Is(err, storage.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer object.Body.Close()
	data, err := io.ReadAll(io.LimitReader(object.Body, sha256.Size*2+1))
	if err != nil {
		return "", err
	}
	if len(data) != sha256.Size*2 {
		return "", storage.ErrCorruptObject
	}
	return string(data), nil
}

func saveStateBinding(ctx context.Context, payload storage.Store, binding string) error {
	_, err := payload.Put(ctx, stateBindingKey, strings.NewReader(binding), int64(len(binding)), storage.PutOptions{IfAbsent: true})
	if err == nil {
		return nil
	}
	if errors.Is(err, storage.ErrAlreadyExists) || errors.Is(err, storage.ErrConditionFailed) || errors.Is(err, storage.ErrUnknownCommit) {
		actual, readErr := readStateBinding(ctx, payload)
		if readErr == nil && actual == binding {
			return nil
		}
	}
	return err
}
