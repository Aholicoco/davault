package meta

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestNodesMoveDeleteAndVersions(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	root, err := s.GetNodeByPath(ctx, "/")
	if err != nil || !root.IsDir {
		t.Fatalf("expected seeded root dir, got %+v err=%v", root, err)
	}

	n1, v1, err := s.UpsertFileVersion(ctx, "/notes/a.md", 100, "sha1", "notes/a.md", time.Now())
	if err != nil {
		t.Fatalf("UpsertFileVersion v1: %v", err)
	}
	if v1.VersionNo != 1 {
		t.Fatalf("expected version 1, got %d", v1.VersionNo)
	}

	n2, v2, err := s.UpsertFileVersion(ctx, "/notes/a.md", 200, "sha2", "notes/a.md", time.Now())
	if err != nil {
		t.Fatalf("UpsertFileVersion v2: %v", err)
	}
	if n2.ID != n1.ID || v2.VersionNo != 2 {
		t.Fatalf("expected same node and version 2, got node=%s ver=%d", n2.ID, v2.VersionNo)
	}

	// Move directory
	if err := s.MoveNode(ctx, "/notes", "/archive/notes"); err != nil {
		t.Fatalf("MoveNode: %v", err)
	}
	moved, err := s.GetNodeByPath(ctx, "/archive/notes/a.md")
	if err != nil {
		t.Fatalf("GetNodeByPath moved: %v", err)
	}
	if moved.ID != n1.ID {
		t.Fatalf("moved node id mismatch")
	}

	// Replica counting
	b1 := &RemoteBackend{Name: "s3-main", DriverType: "s3", Layout: LayoutPackEnc, Priority: 10, EncryptedConfig: "enc", Enabled: true}
	if err := s.CreateBackend(ctx, b1); err != nil {
		t.Fatalf("CreateBackend: %v", err)
	}
	if err := s.InsertChunks(ctx, []DataChunk{{
		VersionID: v2.ID, ChunkIndex: 0, ObjectKey: "packs/p1.dvp", Offset: 16, RawSize: 200, CipherSize: 228, Compression: "none", Nonce: make([]byte, 12), ChunkSHA256: "sha2",
	}}); err != nil {
		t.Fatalf("InsertChunks: %v", err)
	}
	cnt, err := s.CountSyncedReplicas(ctx, v2.ID)
	if err != nil || cnt != 0 {
		t.Fatalf("expected 0 synced replicas before upload, got %d err=%v", cnt, err)
	}
	if err := s.UpsertRemoteObject(ctx, &RemoteObject{
		BackendID: b1.ID, ObjectKey: "packs/p1.dvp", ObjectType: ObjectTypePack, RemoteRef: "k1", Size: 300, SyncState: SyncSynced,
	}); err != nil {
		t.Fatalf("UpsertRemoteObject: %v", err)
	}
	cnt, err = s.CountSyncedReplicas(ctx, v2.ID)
	if err != nil || cnt != 1 {
		t.Fatalf("expected 1 synced replica after upload, got %d err=%v", cnt, err)
	}

	// Soft delete keeps path reusable
	if err := s.SoftDeleteNode(ctx, "/archive/notes/a.md"); err != nil {
		t.Fatalf("SoftDeleteNode: %v", err)
	}
	if _, err := s.GetNodeByPath(ctx, "/archive/notes/a.md"); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
	if _, _, err := s.UpsertFileVersion(ctx, "/archive/notes/a.md", 50, "sha3", "archive/notes/a.md", time.Now()); err != nil {
		t.Fatalf("expected recreating deleted path to succeed: %v", err)
	}
}

func TestJobQueueDedupeClaimRetry(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	j, created, err := s.EnqueueJob(ctx, JobTypeUploadObject, "dedupe:1", `{"a":1}`, 2)
	if err != nil || !created || j == nil {
		t.Fatalf("EnqueueJob first: created=%v err=%v", created, err)
	}
	_, created2, err := s.EnqueueJob(ctx, JobTypeUploadObject, "dedupe:1", `{"a":1}`, 2)
	if err != nil || created2 {
		t.Fatalf("expected deduped second enqueue, created=%v err=%v", created2, err)
	}
	claimed, err := s.ClaimNextJob(ctx)
	if err != nil || claimed == nil || claimed.ID != j.ID {
		t.Fatalf("ClaimNextJob mismatch: %+v err=%v", claimed, err)
	}
	terminal, err := s.FailJob(ctx, j.ID, "temp error")
	if err != nil || terminal {
		t.Fatalf("expected non-terminal fail on retry 1, terminal=%v err=%v", terminal, err)
	}
	if err := s.RetryJob(ctx, j.ID); err != nil {
		t.Fatalf("RetryJob: %v", err)
	}
	claimed, err = s.ClaimNextJob(ctx)
	if err != nil || claimed == nil {
		t.Fatalf("expected reclaimable after manual retry")
	}
	if err := s.CompleteJob(ctx, j.ID); err != nil {
		t.Fatalf("CompleteJob: %v", err)
	}
}

func TestRoutingRulesAndResolution(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	if !MatchPathPattern("/notes/**", "/notes/a.md") || !MatchPathPattern("/notes/**", "/notes/sub/deep/b.md") {
		t.Fatalf("recursive /** match failed")
	}
	if MatchPathPattern("/notes/**", "/photos/a.jpg") {
		t.Fatalf("unexpected match for /photos/a.jpg")
	}
	if !MatchPathPattern("*.jpg", "/photos/2026/pic.JPG") {
		t.Fatalf("extension basename glob failed")
	}

	bA := &RemoteBackend{Name: "A", DriverType: "localfs", Layout: LayoutPackEnc, Priority: 10, EncryptedConfig: "e", Enabled: true}
	bB := &RemoteBackend{Name: "B", DriverType: "localfs", Layout: LayoutPackEnc, Priority: 20, EncryptedConfig: "e", Enabled: true}
	if err := s.CreateBackend(ctx, bA); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateBackend(ctx, bB); err != nil {
		t.Fatal(err)
	}
	enabled := []RemoteBackend{*bA, *bB}

	if err := s.CreateRoutingRule(ctx, &RoutingRule{
		Name: "notes-to-A", PathPattern: "/notes/**", BackendIDs: []string{bA.ID}, Priority: 10, StopOnMatch: true, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateRoutingRule(ctx, &RoutingRule{
		Name: "large-to-B", PathPattern: "/**", MinSize: 1024, BackendIDs: []string{bB.ID}, Priority: 20, StopOnMatch: true, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	got1, _ := s.ResolveTargetBackends(ctx, "/notes/big.md", 2048, enabled)
	if len(got1) != 1 || got1[0].ID != bA.ID {
		t.Fatalf("expected /notes/big.md -> A only (stop_on_match), got %+v", got1)
	}
	got2, _ := s.ResolveTargetBackends(ctx, "/archive/big.zip", 2048, enabled)
	if len(got2) != 1 || got2[0].ID != bB.ID {
		t.Fatalf("expected /archive/big.zip -> B only, got %+v", got2)
	}
	got3, _ := s.ResolveTargetBackends(ctx, "/misc.txt", 100, enabled)
	if len(got3) != 2 {
		t.Fatalf("expected unmatched /misc.txt -> fallback all 2 backends, got %d", len(got3))
	}
}

func TestManifestExportImport(t *testing.T) {
	ctx := context.Background()
	src := openTestStore(t)
	b1 := &RemoteBackend{Name: "tg-main", DriverType: "telegram", Layout: LayoutPackEnc, Priority: 10, EncryptedConfig: "enc1", Enabled: true}
	if err := src.CreateBackend(ctx, b1); err != nil {
		t.Fatal(err)
	}
	n, v, err := src.UpsertFileVersion(ctx, "/notes/secret.md", 42, "abc123", "notes/secret.md", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := src.InsertChunks(ctx, []DataChunk{{
		VersionID: v.ID, ChunkIndex: 0, ObjectKey: "packs/p1.dvp", Offset: 16, RawSize: 42, CipherSize: 70, Compression: "none", Nonce: make([]byte, 12), ChunkSHA256: "abc123",
	}}); err != nil {
		t.Fatal(err)
	}
	if err := src.UpsertRemoteObject(ctx, &RemoteObject{
		BackendID: b1.ID, ObjectKey: "packs/p1.dvp", ObjectType: ObjectTypePack, RemoteRef: `{"ref":1}`, Size: 100, SyncState: SyncSynced,
	}); err != nil {
		t.Fatal(err)
	}
	if err := src.CreateRoutingRule(ctx, &RoutingRule{
		Name: "r1", PathPattern: "/notes/**", BackendIDs: []string{b1.ID}, Priority: 10, StopOnMatch: true, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	md, err := src.ExportManifestData(ctx)
	if err != nil {
		t.Fatalf("ExportManifestData: %v", err)
	}

	dst := openTestStore(t)
	rec := &RemoteBackend{ID: "new-be-id", Name: "tg-restored", DriverType: "telegram", Layout: LayoutPackEnc, Priority: 10, EncryptedConfig: "enc2", Enabled: true}
	stats, err := dst.ImportManifestData(ctx, md, rec, b1.ID, t.TempDir())
	if err != nil {
		t.Fatalf("ImportManifestData: %v", err)
	}
	if stats.ObjectsImported != 1 || stats.RulesImported != 1 {
		t.Fatalf("unexpected import stats: %+v", stats)
	}
	gotNode, err := dst.GetNodeByPath(ctx, "/notes/secret.md")
	if err != nil || gotNode.ID != n.ID {
		t.Fatalf("imported node missing or mismatch: %+v err=%v", gotNode, err)
	}
	gotVer, err := dst.GetVersionByID(ctx, v.ID)
	if err != nil || gotVer.LocalState != LocalStateCold {
		t.Fatalf("expected restored version COLD, got %+v err=%v", gotVer, err)
	}
	cands, err := dst.GetSyncedRemoteObjectsByKey(ctx, "packs/p1.dvp")
	if err != nil || len(cands) != 1 || cands[0].BackendID != "new-be-id" {
		t.Fatalf("expected remapped backend ID new-be-id, got %+v err=%v", cands, err)
	}
}

