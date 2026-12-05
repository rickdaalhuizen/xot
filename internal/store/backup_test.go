package store_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/rickdaalhuizen/xot/internal/store"
)

func TestBackupHoldsTheDataAndRefusesToOverwrite(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "xot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.SetSetting(ctx, "provider", "openai"); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "copy.db")

	if err := db.Backup(ctx, target); err != nil {
		t.Fatal(err)
	}
	copied, err := store.Open(target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { copied.Close() })
	if got, err := copied.Setting(ctx, "provider"); err != nil || got != "openai" {
		t.Fatalf("copied setting = %q, %v, want openai", got, err)
	}
	if err := db.Backup(ctx, target); err == nil {
		t.Fatal("a second backup to the same path succeeded, want an error")
	}
}
