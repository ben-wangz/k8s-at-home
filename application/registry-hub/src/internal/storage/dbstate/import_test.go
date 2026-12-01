package dbstate

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"registry-hub/internal/storage"
	"registry-hub/internal/storage/filesystem"
)

type interruptedImport struct {
	storage.Store
}

func (s interruptedImport) Get(ctx context.Context, key string) (storage.Object, error) {
	if key == "state/b" {
		return storage.Object{}, storage.ErrUnavailable
	}
	return s.Store.Get(ctx, key)
}

func TestImportResumesMatchingRowsAndRejectsDivergence(t *testing.T) {
	ctx := t.Context()
	source, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	for _, key := range []string{"state/a", "state/b"} {
		if _, err := source.Put(ctx, key, strings.NewReader("old"), 3, storage.PutOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	include := func(string) bool { return true }
	for _, mutate := range []bool{false, true} {
		database, err := Open(ctx, "sqlite", filepath.Join(t.TempDir(), "state.db"), 1)
		if err != nil {
			t.Fatal(err)
		}
		defer database.Close()
		first, err := database.Import(ctx, interruptedImport{source}, "fixture", include)
		if !errors.Is(err, storage.ErrUnavailable) || first.Objects != 1 {
			t.Fatalf("interrupted import = %+v, %v", first, err)
		}
		if phase, err := database.Activation(ctx, "fixture"); err != nil || phase != "importing" {
			t.Fatalf("partial import phase = %q, %v", phase, err)
		}
		if mutate {
			if _, err := source.Put(ctx, "state/a", strings.NewReader("new"), 3, storage.PutOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		result, err := database.Import(ctx, source, "fixture", include)
		if mutate {
			if !errors.Is(err, storage.ErrConditionFailed) {
				t.Fatalf("divergent import error = %v", err)
			}
		} else if err != nil || result.Objects != 2 || result.Bytes != 6 {
			t.Fatalf("resumed import = %+v, %v", result, err)
		}
	}
}
