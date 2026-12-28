package engine

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/davault/davault/internal/crypto"
	"github.com/davault/davault/internal/meta"
	"github.com/google/uuid"
)

type GCRunResult struct {
	RanAt          time.Time `json:"ran_at"`
	PurgedNodes    int       `json:"purged_nodes"`
	PurgedVersions int       `json:"purged_versions"`
	DeletedObjects int       `json:"deleted_objects"`
	CompactedPacks int       `json:"compacted_packs"`
	ReclaimedBytes int64     `json:"reclaimed_bytes"`
	Errors         []string  `json:"errors,omitempty"`
}

// RunGCNow executes retention pruning, orphan remote object cleanup, and fragmented DVP1 pack compaction.
func (e *Engine) RunGCNow(ctx context.Context) (*GCRunResult, error) {
	e.flushRunning.Lock()
	defer e.flushRunning.Unlock()

	pol := e.GetMaintenancePolicy(ctx)
	res := &GCRunResult{RanAt: time.Now().UTC()}

	// 1. Purge expired soft-deleted trash and stale historical versions.
	pNodes, pVers, err := e.store.PurgeExpiredVersionsAndTrash(ctx, pol.TrashRetentionDays, pol.KeepLastVersions)
	if err != nil {
		return nil, err
	}
	res.PurgedNodes = pNodes
	res.PurgedVersions = pVers
	if pVers > 0 {
		e.Metrics.GCPurgedVersionsTotal.Add(int64(pVers))
	}

	// 2. Delete orphan remote objects (no longer referenced by any data_chunks or file_versions).
	orphans, err := e.store.ListOrphanRemoteObjects(ctx)
	if err != nil {
		return nil, err
	}
	for _, ro := range orphans {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		_, drv, err := e.backends.GetDriver(ctx, ro.BackendID)
		if err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("orphan %s driver: %v", ro.ObjectKey, err))
			continue
		}
		if err := drv.Delete(ctx, ro.ObjectKey, ro.RemoteRef); err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("delete orphan %s: %v", ro.ObjectKey, err))
			continue
		}
		if err := e.store.DeleteRemoteObjectByID(ctx, ro.ID); err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("db delete orphan %s: %v", ro.ObjectKey, err))
			continue
		}
		_ = os.Remove(e.stagePath(ro.ObjectKey))
		res.DeletedObjects++
		res.ReclaimedBytes += ro.Size
		e.Metrics.GCDeletedObjectsTotal.Add(1)
	}

	// 3. Compact fragmented DVP1 packs where dead byte ratio >= pol.CompactDeadRatio.
	packStats, err := e.store.ListPackUsageStats(ctx)
	if err != nil {
		return nil, err
	}
	for _, ps := range packStats {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		if ps.LiveChunks == 0 || ps.DeadRatio < pol.CompactDeadRatio {
			continue
		}
		saved, cerr := e.compactSinglePack(ctx, ps)
		if cerr != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("compact %s: %v", ps.ObjectKey, cerr))
			continue
		}
		res.CompactedPacks++
		if saved > 0 {
			res.ReclaimedBytes += saved
		}
		e.Metrics.GCCompactedPacksTotal.Add(1)
	}

	e.saveLastOpResult(ctx, metaKeyLastGCResult, res)
	if res.PurgedNodes > 0 || res.PurgedVersions > 0 || res.DeletedObjects > 0 || res.CompactedPacks > 0 {
		_ = e.store.AppendAuditLog(ctx, "maintenance", "GC_COMPACT", "", fmt.Sprintf("purged_nodes=%d purged_vers=%d deleted_objs=%d compacted_packs=%d reclaimed=%d",
			res.PurgedNodes, res.PurgedVersions, res.DeletedObjects, res.CompactedPacks, res.ReclaimedBytes))
		e.mu.Lock()
		e.manifestDirty = true
		e.mu.Unlock()
		_, _ = e.BackupManifestNow(ctx)
	}
	return res, nil
}

// compactSinglePack crash-safely repacks all surviving chunks from oldPack into a new DVP1 packfile,
// uploads to every enabled backend holding oldPack, atomically remaps data_chunks, and deletes oldPack.
func (e *Engine) compactSinglePack(ctx context.Context, ps meta.PackUsage) (reclaimed int64, err error) {
	liveChunks, err := e.store.ListChunksByObjectKey(ctx, ps.ObjectKey)
	if err != nil || len(liveChunks) == 0 {
		return 0, err
	}
	oldRemoteObjs, err := e.store.ListRemoteObjectsByKey(ctx, ps.ObjectKey)
	if err != nil {
		return 0, err
	}
	// Determine target enabled backends that currently hold this pack.
	var targetBackends []meta.RemoteObject
	for _, ro := range oldRemoteObjs {
		if ro.SyncState != meta.SyncSynced {
			continue
		}
		b, berr := e.store.GetBackendByID(ctx, ro.BackendID)
		if berr == nil && b.Enabled {
			targetBackends = append(targetBackends, ro)
		}
	}
	if len(targetBackends) == 0 {
		return 0, fmt.Errorf("no enabled synced backend holds %s", ps.ObjectKey)
	}

	newPackKey := "packs/" + uuid.NewString() + ".dvp"
	stageFile := e.stagePath(newPackKey)
	if err := os.MkdirAll(filepath.Dir(stageFile), 0o755); err != nil {
		return 0, err
	}
	tmpFile := stageFile + ".compact.tmp"
	f, err := os.Create(tmpFile)
	if err != nil {
		return 0, err
	}
	cleanup := func() {
		f.Close()
		_ = os.Remove(tmpFile)
	}

	packHasher := sha256.New()
	mw := io.MultiWriter(f, packHasher)

	var header [PackHeaderSize]byte
	copy(header[0:4], PackMagic)
	binary.BigEndian.PutUint16(header[4:6], PackVersion)
	if _, err := mw.Write(header[:]); err != nil {
		cleanup()
		return 0, err
	}

	offset := int64(PackHeaderSize)
	updatedChunks := make([]meta.DataChunk, 0, len(liveChunks))
	footerEntries := make([]packFooterEntry, 0, len(liveChunks))

	for _, ch := range liveChunks {
		plain, err := e.Recall.fetchAndDecryptChunk(ctx, ch)
		if err != nil {
			cleanup()
			return 0, fmt.Errorf("fetch chunk %s: %w", ch.ID, err)
		}
		payload, compAlg, err := crypto.CompressSmart("repack.bin", plain)
		if err != nil {
			cleanup()
			return 0, err
		}
		nonce, ct, err := e.cipher.EncryptBlock(newPackKey, ch.ChunkIndex, int64(len(plain)), payload)
		if err != nil {
			cleanup()
			return 0, err
		}
		if _, err := mw.Write(nonce); err != nil {
			cleanup()
			return 0, err
		}
		if _, err := mw.Write(ct); err != nil {
			cleanup()
			return 0, err
		}
		cipherSize := int64(len(nonce) + len(ct))
		updated := ch
		updated.ObjectKey = newPackKey
		updated.Offset = offset
		updated.CipherSize = cipherSize
		updated.Compression = compAlg
		updated.Nonce = nonce
		updatedChunks = append(updatedChunks, updated)

		footerEntries = append(footerEntries, packFooterEntry{
			VersionID:   ch.VersionID,
			Offset:      offset,
			RawSize:     int64(len(plain)),
			CipherSize:  cipherSize,
			Compression: compAlg,
			SHA256:      ch.ChunkSHA256,
		})
		offset += cipherSize
	}

	footerJSON, err := json.Marshal(footerEntries)
	if err != nil {
		cleanup()
		return 0, err
	}
	if _, err := mw.Write(footerJSON); err != nil {
		cleanup()
		return 0, err
	}
	var footerLen [4]byte
	binary.BigEndian.PutUint32(footerLen[:], uint32(len(footerJSON)))
	if _, err := mw.Write(footerLen[:]); err != nil {
		cleanup()
		return 0, err
	}
	if _, err := mw.Write([]byte(PackFooterMagic)); err != nil {
		cleanup()
		return 0, err
	}
	newPackSize := offset + int64(len(footerJSON)) + 8

	if err := f.Sync(); err != nil {
		cleanup()
		return 0, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpFile)
		return 0, err
	}
	defer os.Remove(tmpFile)

	newPackSHA := hex.EncodeToString(packHasher.Sum(nil))

	// Upload compacted pack to EVERY target backend before remapping pointers.
	type uploadedRef struct {
		backendID string
		ref       string
		size      int64
	}
	var uploaded []uploadedRef
	for _, target := range targetBackends {
		_, drv, err := e.backends.GetDriver(ctx, target.BackendID)
		if err != nil {
			return 0, err
		}
		rf, err := os.Open(tmpFile)
		if err != nil {
			return 0, err
		}
		putRes, putErr := drv.Put(ctx, newPackKey, rf, newPackSize)
		rf.Close()
		if putErr != nil {
			return 0, fmt.Errorf("upload compacted pack to backend %s: %w", target.BackendID, putErr)
		}
		uploaded = append(uploaded, uploadedRef{backendID: target.BackendID, ref: putRes.RemoteRef, size: putRes.Size})
	}

	// Register new remote_objects and atomically switch data_chunks to newPackKey.
	now := time.Now().UTC()
	for _, u := range uploaded {
		if err := e.store.UpsertRemoteObject(ctx, &meta.RemoteObject{
			BackendID:  u.backendID,
			ObjectKey:  newPackKey,
			ObjectType: meta.ObjectTypePack,
			RemoteRef:  u.ref,
			Size:       u.size,
			SHA256:     newPackSHA,
			SyncState:  meta.SyncSynced,
			VerifiedAt: &now,
		}); err != nil {
			return 0, err
		}
	}
	if err := e.store.RemapChunksAtomically(ctx, updatedChunks); err != nil {
		return 0, err
	}

	// Now safely delete old fragmented pack from all backends and DB.
	for _, old := range oldRemoteObjs {
		if _, drv, derr := e.backends.GetDriver(ctx, old.BackendID); derr == nil {
			_ = drv.Delete(ctx, old.ObjectKey, old.RemoteRef)
		}
		_ = e.store.DeleteRemoteObjectByID(ctx, old.ID)
	}
	_ = os.Remove(e.stagePath(ps.ObjectKey))

	if ps.TotalBytes > newPackSize {
		return ps.TotalBytes - newPackSize, nil
	}
	return 0, nil
}
