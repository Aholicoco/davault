package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/davault/davault/internal/meta"
)

func TestAutoEvictLRUAndPinGuard(t *testing.T) {
	ctx := context.Background()
	e, store, c, dir := setupTestEngine(t, nil)
	addLocalFSBackend(t, store, c, "bak1", filepath.Join(dir, "bak1"), 10)

	// Create 4 files of 10 KiB each (40 KiB total).
	var nodes []*meta.Node
	var vers []*meta.FileVersion
	for i := 0; i < 4; i++ {
		buf := bytes.Repeat([]byte{byte('A' + i)}, 10*1024)
		n, v := writeTrackedFile(t, e, store, fmt.Sprintf("/files/f%d.bin", i), buf)
		nodes = append(nodes, n)
		vers = append(vers, v)
	}
	// Stagger atimes: f0 oldest (pinned), f1 second oldest, f2 third, f3 newest.
	base := time.Now().UTC().Add(-10 * time.Hour)
	for i, n := range nodes {
		if err := store.UpdateAtime(ctx, n.ID, base.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SetPinned(ctx, nodes[0].ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.FlushNow(ctx); err != nil {
		t.Fatal(err)
	}

	// Set MaxLocalBytes = 25 KiB (target ~20 KiB -> needs to free 20 KiB -> evicts f1 & f2, keeps pinned f0 & newest f3).
	if _, err := e.SaveMaintenancePolicy(ctx, MaintenancePolicy{
		AutoEvictEnabled:     true,
		MaxLocalBytes:        25 * 1024,
		DiskHighWatermarkPct: 99,
		DiskLowWatermarkPct:  90,
		EvictMinAgeSec:       3600,
		GCEnabled:            true,
		TrashRetentionDays:   30,
		KeepLastVersions:     5,
		CompactDeadRatio:     0.5,
		VerifyEnabled:        true,
		VerifyAutoHeal:       true,
	}); err != nil {
		t.Fatal(err)
	}

	res, err := e.RunAutoEvictNow(ctx, false)
	if err != nil {
		t.Fatalf("RunAutoEvictNow: %v", err)
	}
	if !res.Triggered || res.EvictedFiles != 2 || res.EvictedBytes != 20*1024 {
		t.Fatalf("unexpected evict result: %+v", res)
	}

	checkState := func(idx int, want string) {
		v, err := store.GetVersionByID(ctx, vers[idx].ID)
		if err != nil || v.LocalState != want {
			t.Fatalf("f%d local_state=%s want=%s err=%v", idx, v.LocalState, want, err)
		}
	}
	checkState(0, meta.LocalStateHot)  // pinned!
	checkState(1, meta.LocalStateCold) // LRU #1
	checkState(2, meta.LocalStateCold) // LRU #2
	checkState(3, meta.LocalStateHot)  // newest stays HOT
}

func TestGCPurgeAndPackfileCompaction(t *testing.T) {
	ctx := context.Background()
	e, store, c, dir := setupTestEngine(t, nil)
	bakDir := filepath.Join(dir, "bak-gc")
	addLocalFSBackend(t, store, c, "bak1", bakDir, 10)

	// Write 4 incompressible random 4 KiB files -> packed into 1 DVP1 pack (~16 KiB).
	survivor := make([]byte, 4096)
	_, _ = rand.Read(survivor)
	_, vKeep := writeTrackedFile(t, e, store, "/docs/keep.bin", survivor)
	for i := 0; i < 3; i++ {
		junk := make([]byte, 4096)
		_, _ = rand.Read(junk)
		writeTrackedFile(t, e, store, fmt.Sprintf("/docs/drop-%d.bin", i), junk)
	}
	if _, err := e.FlushNow(ctx); err != nil {
		t.Fatal(err)
	}

	origPacks, _ := os.ReadDir(filepath.Join(bakDir, "packs"))
	if len(origPacks) != 1 {
		t.Fatalf("expected 1 initial pack, got %d", len(origPacks))
	}
	oldPackName := origPacks[0].Name()
	oldPackInfo, _ := origPacks[0].Info()

	// Soft-delete 3 of 4 files (~75% dead > 50% compact threshold).
	for i := 0; i < 3; i++ {
		if err := store.SoftDeleteNode(ctx, fmt.Sprintf("/docs/drop-%d.bin", i)); err != nil {
			t.Fatal(err)
		}
	}

	// Configure TrashRetentionDays = 0 so GC purges them immediately and compacts the pack.
	if _, err := e.SaveMaintenancePolicy(ctx, MaintenancePolicy{
		GCEnabled:          true,
		TrashRetentionDays: 0,
		KeepLastVersions:   5,
		CompactDeadRatio:   0.5,
		VerifyEnabled:      true,
		VerifyAutoHeal:     true,
	}); err != nil {
		t.Fatal(err)
	}

	gcRes, err := e.RunGCNow(ctx)
	if err != nil {
		t.Fatalf("RunGCNow: %v", err)
	}
	if gcRes.PurgedNodes != 3 || gcRes.CompactedPacks != 1 || gcRes.ReclaimedBytes <= 0 {
		t.Fatalf("unexpected GC result: %+v", gcRes)
	}

	newPacks, _ := os.ReadDir(filepath.Join(bakDir, "packs"))
	if len(newPacks) != 1 || newPacks[0].Name() == oldPackName {
		t.Fatalf("expected old pack replaced by 1 new compacted pack, got %v", newPacks)
	}
	newPackInfo, _ := newPacks[0].Info()
	if newPackInfo.Size() >= oldPackInfo.Size() {
		t.Fatalf("expected compacted pack smaller than old pack: new=%d old=%d", newPackInfo.Size(), oldPackInfo.Size())
	}

	// Evict keep.bin and recall from the newly compacted pack!
	keepNode, _ := store.GetNodeByPath(ctx, "/docs/keep.bin")
	if err := e.Recall.EvictLocalVersion(ctx, keepNode.ID, "test"); err != nil {
		t.Fatalf("EvictLocalVersion: %v", err)
	}
	var out bytes.Buffer
	if err := e.Recall.StreamVersion(ctx, vKeep.ID, &out); err != nil {
		t.Fatalf("StreamVersion after compaction: %v", err)
	}
	if !bytes.Equal(out.Bytes(), survivor) {
		t.Fatalf("recalled survivor content mismatch after compaction")
	}
}

func TestVerifyScrubAndAutoSelfHeal(t *testing.T) {
	ctx := context.Background()
	e, store, c, dir := setupTestEngine(t, nil)
	dirA := filepath.Join(dir, "bakA")
	dirB := filepath.Join(dir, "bakB")
	addLocalFSBackend(t, store, c, "primary", dirA, 10)
	addLocalFSBackend(t, store, c, "secondary", dirB, 20)

	secret := []byte("highly valuable document protected by dual-backend scrubbing and self-healing")
	n, v := writeTrackedFile(t, e, store, "/vault/doc.txt", secret)
	if _, err := e.FlushNow(ctx); err != nil {
		t.Fatal(err)
	}

	// Corrupt a byte inside the pack file on primary (dirA) while keeping exact file size!
	entries, _ := os.ReadDir(filepath.Join(dirA, "packs"))
	if len(entries) != 1 {
		t.Fatalf("expected 1 pack in dirA, got %d", len(entries))
	}
	corruptPath := filepath.Join(dirA, "packs", entries[0].Name())
	raw, err := os.ReadFile(corruptPath)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)/2] ^= 0xFF
	if err := os.WriteFile(corruptPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	// Run full decrypt scrub -> detects corruption on primary and auto-heals from secondary!
	vRes, err := e.RunVerifyNow(ctx, true)
	if err != nil {
		t.Fatalf("RunVerifyNow: %v", err)
	}
	if vRes.Corrupted != 1 || vRes.Healed != 1 || vRes.Unrecoverable != 0 {
		t.Fatalf("expected 1 corrupted & 1 healed, got %+v", vRes)
	}

	// Verify second scrub reports 0 corruption.
	vRes2, err := e.RunVerifyNow(ctx, true)
	if err != nil {
		t.Fatalf("second RunVerifyNow: %v", err)
	}
	if vRes2.Corrupted != 0 || vRes2.Healthy != vRes2.Checked {
		t.Fatalf("expected all healthy after self-heal, got %+v", vRes2)
	}

	// Destroy secondary now & evict local copy -> recall MUST succeed from the healed primary!
	_ = os.RemoveAll(dirB)
	if err := e.Recall.EvictLocalVersion(ctx, n.ID, "test"); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := e.Recall.StreamVersion(ctx, v.ID, &out); err != nil {
		t.Fatalf("recall from healed primary failed: %v", err)
	}
	if !bytes.Equal(out.Bytes(), secret) {
		t.Fatalf("healed primary returned wrong bytes")
	}

	// Check Prometheus metrics exposition contains expected series.
	prom, err := e.RenderPrometheusMetrics(ctx)
	if err != nil {
		t.Fatalf("RenderPrometheusMetrics: %v", err)
	}
	for _, want := range []string{"davault_files_total 1", "davault_verify_healed_total 1", "davault_verify_corrupt_total 1"} {
		if !strings.Contains(prom, want) {
			t.Fatalf("prometheus metrics missing %q:\n%s", want, prom)
		}
	}
}
