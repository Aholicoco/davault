package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/davault/davault/internal/config"
	"github.com/davault/davault/internal/crypto"
	"github.com/davault/davault/internal/meta"
	"github.com/davault/davault/internal/storage"
)

func setupTestEngine(t *testing.T, tweak func(*config.Config)) (*Engine, *meta.Store, *crypto.Cipher, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Storage.DataDir = dir
	cfg.Storage.LocalDir = filepath.Join(dir, "files")
	cfg.Storage.TempDir = filepath.Join(dir, "tmp")
	cfg.Storage.DBPath = filepath.Join(dir, "davault.db")
	if tweak != nil {
		tweak(cfg)
	}
	if err := os.MkdirAll(cfg.Storage.LocalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := meta.Open(cfg.Storage.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	c, err := crypto.NewCipher("test-master-password", nil)
	if err != nil {
		t.Fatal(err)
	}
	e := New(cfg, store, c, storage.NewDefaultRegistry(), nil)
	t.Cleanup(func() { e.Stop() })
	return e, store, c, dir
}

func addLocalFSBackend(t *testing.T, store *meta.Store, c *crypto.Cipher, name, rootDir string, priority int) *meta.RemoteBackend {
	t.Helper()
	rawCfg, _ := json.Marshal(storage.LocalFSConfig{RootDir: rootDir})
	encCfg, err := c.EncryptSecret(rawCfg)
	if err != nil {
		t.Fatal(err)
	}
	b := &meta.RemoteBackend{
		Name:            name,
		DriverType:      "localfs",
		Layout:          meta.LayoutPackEnc,
		Priority:        priority,
		EncryptedConfig: encCfg,
		Enabled:         true,
	}
	if err := store.CreateBackend(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	return b
}

func writeTrackedFile(t *testing.T, e *Engine, store *meta.Store, vPath string, data []byte) (*meta.Node, *meta.FileVersion) {
	t.Helper()
	rel := meta.RelPath(vPath)
	full := filepath.Join(e.cfg.Storage.LocalDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, data, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	n, v, err := store.UpsertFileVersion(context.Background(), vPath, int64(len(data)), hex.EncodeToString(sum[:]), rel, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return n, v
}

func TestPackfileBatchEncryptionAndSingleFileRecall(t *testing.T) {
	ctx := context.Background()
	e, store, c, dir := setupTestEngine(t, nil)
	bDir := filepath.Join(dir, "remote1")
	addLocalFSBackend(t, store, c, "primary", bDir, 10)

	var nodes []*meta.Node
	var versions []*meta.FileVersion
	contents := make(map[string][]byte)
	for i := 0; i < 25; i++ {
		vp := fmt.Sprintf("/notes/note-%02d.md", i)
		body := []byte(fmt.Sprintf("SECRET_PLAINTEXT_MARKER_%02d - hello obsidian world!", i))
		n, v := writeTrackedFile(t, e, store, vp, body)
		nodes = append(nodes, n)
		versions = append(versions, v)
		contents[v.ID] = body
	}

	processed, err := e.FlushNow(ctx)
	if err != nil {
		t.Fatalf("FlushNow: %v", err)
	}
	if processed != 1 {
		t.Fatalf("expected 1 packed upload job for 25 small files, got %d", processed)
	}

	// Verify only 1 pack file exists on backend (manifests/latest.dvman is stored separately) and contains no plaintext marker.
	var packFiles []string
	_ = filepath.WalkDir(filepath.Join(bDir, "packs"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			packFiles = append(packFiles, p)
		}
		return nil
	})
	if len(packFiles) != 1 {
		t.Fatalf("expected 1 remote pack file, got %d: %v", len(packFiles), packFiles)
	}
	if _, err := os.Stat(filepath.Join(bDir, ManifestObjectKey)); err != nil {
		t.Fatalf("expected manifest snapshot uploaded after FlushNow: %v", err)
	}
	rawPack, _ := os.ReadFile(packFiles[0])
	if bytes.Contains(rawPack, []byte("SECRET_PLAINTEXT_MARKER")) {
		t.Fatalf("remote pack leaked plaintext!")
	}

	// Evict note-13 and recall via StreamVersion & RestoreVersionToLocal.
	targetIdx := 13
	if err := e.Recall.EvictLocalVersion(ctx, nodes[targetIdx].ID, "test"); err != nil {
		t.Fatalf("EvictLocalVersion: %v", err)
	}
	var buf bytes.Buffer
	if err := e.Recall.StreamVersion(ctx, versions[targetIdx].ID, &buf); err != nil {
		t.Fatalf("StreamVersion: %v", err)
	}
	if !bytes.Equal(buf.Bytes(), contents[versions[targetIdx].ID]) {
		t.Fatalf("StreamVersion mismatch: got %q", buf.String())
	}
	restoredPath, err := e.Recall.RestoreVersionToLocal(ctx, versions[targetIdx].ID, "")
	if err != nil {
		t.Fatalf("RestoreVersionToLocal: %v", err)
	}
	diskData, err := os.ReadFile(restoredPath)
	if err != nil || !bytes.Equal(diskData, contents[versions[targetIdx].ID]) {
		t.Fatalf("restored disk content mismatch")
	}
}

func TestLargeFileChunkedBackupAndRestore(t *testing.T) {
	ctx := context.Background()
	e, store, c, dir := setupTestEngine(t, func(cfg *config.Config) {
		cfg.Backup.SmallFileThreshold = 64 * 1024
		cfg.Backup.ChunkSize = 32 * 1024
	})
	bDir := filepath.Join(dir, "remote-large")
	addLocalFSBackend(t, store, c, "primary", bDir, 10)

	big := make([]byte, 150*1024)
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	n, v := writeTrackedFile(t, e, store, "/videos/clip.bin", big)

	processed, err := e.FlushNow(ctx)
	if err != nil {
		t.Fatalf("FlushNow: %v", err)
	}
	// 150KB / 32KB = 5 chunks
	if processed != 5 {
		t.Fatalf("expected 5 chunk upload jobs, got %d", processed)
	}
	if err := e.Recall.EvictLocalVersion(ctx, n.ID, "test"); err != nil {
		t.Fatalf("EvictLocalVersion: %v", err)
	}
	restoredPath, err := e.Recall.RestoreVersionToLocal(ctx, v.ID, "")
	if err != nil {
		t.Fatalf("RestoreVersionToLocal: %v", err)
	}
	got, _ := os.ReadFile(restoredPath)
	if !bytes.Equal(got, big) {
		t.Fatalf("large file mismatch after restore: got %d want %d", len(got), len(big))
	}
}

func TestFailoverAndEvictionGuards(t *testing.T) {
	ctx := context.Background()
	e, store, c, dir := setupTestEngine(t, nil)
	b1Dir := filepath.Join(dir, "remote1")
	b2Dir := filepath.Join(dir, "remote2")
	addLocalFSBackend(t, store, c, "primary", b1Dir, 10)
	addLocalFSBackend(t, store, c, "backup", b2Dir, 20)

	data := []byte("critical data guarded by two remote replicas")
	n, v := writeTrackedFile(t, e, store, "/docs/important.txt", data)

	// Guard 1: cannot evict before backup syncs.
	if err := e.Recall.EvictLocalVersion(ctx, n.ID, "test"); !errors.Is(err, ErrUnsafeToEvict) {
		t.Fatalf("expected ErrUnsafeToEvict before sync, got %v", err)
	}

	if _, err := e.FlushNow(ctx); err != nil {
		t.Fatalf("FlushNow: %v", err)
	}

	// Guard 2: cannot evict while pinned.
	if err := store.SetPinned(ctx, n.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := e.Recall.EvictLocalVersion(ctx, n.ID, "test"); !errors.Is(err, ErrUnsafeToEvict) {
		t.Fatalf("expected ErrUnsafeToEvict when pinned, got %v", err)
	}
	if err := store.SetPinned(ctx, n.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := e.Recall.EvictLocalVersion(ctx, n.ID, "test"); err != nil {
		t.Fatalf("EvictLocalVersion after unpin: %v", err)
	}

	// Destroy primary backend files to verify failover to secondary backend.
	if err := os.RemoveAll(b1Dir); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := e.Recall.StreamVersion(ctx, v.ID, &out); err != nil {
		t.Fatalf("expected failover to succeed, got %v", err)
	}
	if !bytes.Equal(out.Bytes(), data) {
		t.Fatalf("failover content mismatch")
	}
}
