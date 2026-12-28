package vfs

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/davault/davault/internal/config"
	"github.com/davault/davault/internal/crypto"
	"github.com/davault/davault/internal/engine"
	"github.com/davault/davault/internal/meta"
	"github.com/davault/davault/internal/storage"
)

func TestVFSLifecycleAndTransparentRecall(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Storage.DataDir = dir
	cfg.Storage.LocalDir = filepath.Join(dir, "files")
	cfg.Storage.TempDir = filepath.Join(dir, "tmp")
	cfg.Storage.DBPath = filepath.Join(dir, "davault.db")
	_ = os.MkdirAll(cfg.Storage.LocalDir, 0o755)

	store, err := meta.Open(cfg.Storage.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	c, err := crypto.NewCipher("vfs-test-key", nil)
	if err != nil {
		t.Fatal(err)
	}
	eng := engine.New(cfg, store, c, storage.NewDefaultRegistry(), nil)
	defer eng.Stop()

	rawCfg, _ := json.Marshal(storage.LocalFSConfig{RootDir: filepath.Join(dir, "remote")})
	encCfg, _ := c.EncryptSecret(rawCfg)
	if err := store.CreateBackend(ctx, &meta.RemoteBackend{
		Name: "b1", DriverType: "localfs", Layout: meta.LayoutPackEnc, Priority: 10, EncryptedConfig: encCfg, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	v := New(store, eng, cfg.Storage.LocalDir, cfg.Storage.TempDir, "/", "admin", true)

	// Mkdir & Write
	if err := v.Mkdir(ctx, "/docs", 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	wf, err := v.OpenFile(ctx, "/docs/hello.md", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatalf("OpenFile write: %v", err)
	}
	want := []byte("# Hello DaVault\nCold recall test content.")
	if _, err := wf.Write(want); err != nil {
		t.Fatal(err)
	}
	if err := wf.Close(); err != nil {
		t.Fatalf("Close write: %v", err)
	}

	// Stat & Readdir
	fi, err := v.Stat(ctx, "/docs/hello.md")
	if err != nil || fi.Size() != int64(len(want)) {
		t.Fatalf("Stat mismatch: fi=%v err=%v", fi, err)
	}
	df, err := v.OpenFile(ctx, "/docs", os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := df.Readdir(0)
	df.Close()
	if err != nil || len(entries) != 1 || entries[0].Name() != "hello.md" {
		t.Fatalf("Readdir unexpected: %+v err=%v", entries, err)
	}

	// Rename
	if err := v.Rename(ctx, "/docs/hello.md", "/docs/renamed.md"); err != nil {
		t.Fatalf("Rename: %v", err)
	}

	// Backup & Evict
	if _, err := eng.FlushNow(ctx); err != nil {
		t.Fatalf("FlushNow: %v", err)
	}
	node, err := store.GetNodeByPath(ctx, "/docs/renamed.md")
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Recall.EvictLocalVersion(ctx, node.ID, "test"); err != nil {
		t.Fatalf("EvictLocalVersion: %v", err)
	}

	// Confirm evicted from disk, yet Stat still returns true size.
	if _, err := os.Stat(filepath.Join(cfg.Storage.LocalDir, "docs/renamed.md")); !os.IsNotExist(err) {
		t.Fatalf("expected physical file removed")
	}
	fi, err = v.Stat(ctx, "/docs/renamed.md")
	if err != nil || fi.Size() != int64(len(want)) {
		t.Fatalf("Stat on COLD file mismatch: fi=%v err=%v", fi, err)
	}

	// Read triggers transparent recall!
	rf, err := v.OpenFile(ctx, "/docs/renamed.md", os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("OpenFile cold recall: %v", err)
	}
	got, err := io.ReadAll(rf)
	rf.Close()
	if err != nil || string(got) != string(want) {
		t.Fatalf("recalled content mismatch: got=%q err=%v", got, err)
	}

	// RemoveAll soft deletes
	if err := v.RemoveAll(ctx, "/docs/renamed.md"); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	if _, err := v.Stat(ctx, "/docs/renamed.md"); !os.IsNotExist(err) {
		t.Fatalf("expected ErrNotExist after RemoveAll")
	}
}
