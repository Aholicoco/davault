package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/davault/davault/internal/config"
	"github.com/davault/davault/internal/crypto"
	"github.com/davault/davault/internal/meta"
	"github.com/google/uuid"
)

const (
	PackMagic       = "DVP1"
	PackFooterMagic = "END1"
	PackVersion     = uint16(1)
	PackHeaderSize  = 16
)

type packFooterEntry struct {
	VersionID   string `json:"version_id"`
	NodePath    string `json:"path"`
	Offset      int64  `json:"offset"`
	RawSize     int64  `json:"raw_size"`
	CipherSize  int64  `json:"cipher_size"`
	Compression string `json:"compression"`
	SHA256      string `json:"sha256"`
}

type uploadObjectPayload struct {
	BackendID  string `json:"backend_id"`
	ObjectKey  string `json:"object_key"`
	ObjectType string `json:"object_type"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256"`
}

type uploadMirrorPayload struct {
	BackendID    string `json:"backend_id"`
	VersionID    string `json:"version_id"`
	ObjectKey    string `json:"object_key"`
	NodePath     string `json:"node_path"`
	LocalRelPath string `json:"local_rel_path"`
	Size         int64  `json:"size"`
	SHA256       string `json:"sha256"`
}

func (e *Engine) stagePath(objectKey string) string {
	return filepath.Join(e.cfg.Storage.TempDir, "stage", filepath.FromSlash(objectKey))
}

func (e *Engine) localPath(relPath string) string {
	return filepath.Join(e.cfg.Storage.LocalDir, filepath.FromSlash(relPath))
}

func backendSignature(backends []meta.RemoteBackend) string {
	ids := make([]string, len(backends))
	for i, b := range backends {
		ids[i] = b.ID
	}
	sort.Strings(ids)
	return strings.Join(ids, ",")
}

// PackAndSchedule groups unsynced HOT versions into routing-isolated DVP1 packs (small files)
// or encrypted chunks (large files) and enqueues persistent upload jobs for matched backends.
func (e *Engine) PackAndSchedule(ctx context.Context) error {
	backends, err := e.store.ListBackends(ctx, true)
	if err != nil {
		return err
	}
	if len(backends) == 0 {
		return nil
	}

	var packBackends []meta.RemoteBackend
	var mirrorBackends []meta.RemoteBackend
	for _, b := range backends {
		if b.Layout == meta.LayoutMirror {
			mirrorBackends = append(mirrorBackends, b)
		} else {
			packBackends = append(packBackends, b)
		}
	}

	// 1. Pack small files & chunk large files honoring routing rules per version.
	if len(packBackends) > 0 {
		smallPending, err := e.store.ListPendingVersions(ctx, e.cfg.Backup.SmallFileThreshold, true)
		if err != nil {
			return err
		}
		if len(smallPending) > 0 {
			grouped := make(map[string][]meta.PendingVersion)
			groupTargets := make(map[string][]meta.RemoteBackend)
			var groupOrder []string

			for _, pv := range smallPending {
				resolved, err := e.store.ResolveTargetBackends(ctx, pv.NodePath, pv.Size, backends)
				if err != nil {
					return err
				}
				var packTargets []meta.RemoteBackend
				for _, tb := range resolved {
					if tb.Layout != meta.LayoutMirror {
						packTargets = append(packTargets, tb)
					}
				}
				if len(packTargets) == 0 {
					continue
				}
				sig := backendSignature(packTargets)
				if _, exists := groupTargets[sig]; !exists {
					groupTargets[sig] = packTargets
					groupOrder = append(groupOrder, sig)
				}
				grouped[sig] = append(grouped[sig], pv)
			}

			for _, sig := range groupOrder {
				if err := e.packSmallVersions(ctx, grouped[sig], groupTargets[sig]); err != nil {
					return err
				}
			}
		}

		largePending, err := e.store.ListPendingVersions(ctx, e.cfg.Backup.SmallFileThreshold, false)
		if err != nil {
			return err
		}
		for _, pv := range largePending {
			resolved, err := e.store.ResolveTargetBackends(ctx, pv.NodePath, pv.Size, backends)
			if err != nil {
				return err
			}
			var packTargets []meta.RemoteBackend
			for _, tb := range resolved {
				if tb.Layout != meta.LayoutMirror {
					packTargets = append(packTargets, tb)
				}
			}
			if len(packTargets) == 0 {
				continue
			}
			if err := e.chunkLargeVersion(ctx, pv, packTargets); err != nil {
				return err
			}
		}

		// Ensure newly added PACK_ENC backends receive existing objects routed to them.
		for _, b := range packBackends {
			missingKeys, err := e.store.ListChunkedObjectKeysMissingOnBackend(ctx, b.ID)
			if err != nil {
				return err
			}
			for _, key := range missingKeys {
				shouldBackfill, err := e.objectRoutesToBackend(ctx, key, b.ID, backends)
				if err != nil || !shouldBackfill {
					continue
				}
				stage := e.stagePath(key)
				fi, err := os.Stat(stage)
				if err != nil {
					if err := e.restageObjectFromPeer(ctx, key, stage); err != nil {
						e.log.Warn("cannot restage object for new backend", "object_key", key, "backend", b.Name, "err", err)
						continue
					}
					fi, err = os.Stat(stage)
					if err != nil {
						continue
					}
				}
				objType := meta.ObjectTypePack
				if len(key) >= 7 && key[:7] == "chunks/" {
					objType = meta.ObjectTypeChunk
				}
				if err := e.scheduleObjectUpload(ctx, b.ID, key, objType, fi.Size(), ""); err != nil {
					return err
				}
			}
		}
	}

	// 2. Schedule MIRROR uploads honoring routing rules.
	for _, b := range mirrorBackends {
		missing, err := e.store.ListHotVersionsMissingMirror(ctx, b.ID)
		if err != nil {
			return err
		}
		for _, pv := range missing {
			resolved, err := e.store.ResolveTargetBackends(ctx, pv.NodePath, pv.Size, backends)
			if err != nil {
				return err
			}
			routed := false
			for _, tb := range resolved {
				if tb.ID == b.ID {
					routed = true
					break
				}
			}
			if !routed {
				continue
			}
			if err := e.scheduleMirrorUpload(ctx, b.ID, pv); err != nil {
				return err
			}
		}
	}

	return nil
}

func (e *Engine) objectRoutesToBackend(ctx context.Context, objectKey, backendID string, allEnabled []meta.RemoteBackend) (bool, error) {
	vers, err := e.store.ListVersionsForObjectKey(ctx, objectKey)
	if err != nil {
		return false, err
	}
	if len(vers) == 0 {
		return false, nil
	}
	for _, pv := range vers {
		targets, err := e.store.ResolveTargetBackends(ctx, pv.NodePath, pv.Size, allEnabled)
		if err != nil {
			return false, err
		}
		for _, tb := range targets {
			if tb.ID == backendID {
				return true, nil
			}
		}
	}
	return false, nil
}

func (e *Engine) packSmallVersions(ctx context.Context, pending []meta.PendingVersion, backends []meta.RemoteBackend) error {
	var batch []meta.PendingVersion
	var batchBytes int64
	flushBatch := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := e.writePackBatch(ctx, batch, backends)
		batch = nil
		batchBytes = 0
		return err
	}

	for _, pv := range pending {
		if len(batch) > 0 && batchBytes+pv.Size > e.cfg.Backup.PackTargetSize {
			if err := flushBatch(); err != nil {
				return err
			}
		}
		batch = append(batch, pv)
		batchBytes += pv.Size
	}
	return flushBatch()
}

func (e *Engine) writePackBatch(ctx context.Context, batch []meta.PendingVersion, backends []meta.RemoteBackend) error {
	packID := uuid.NewString()
	objectKey := "packs/" + packID + ".dvp"
	stageFile := e.stagePath(objectKey)
	if err := os.MkdirAll(filepath.Dir(stageFile), 0o755); err != nil {
		return err
	}

	tmpFile := stageFile + ".tmp"
	f, err := os.Create(tmpFile)
	if err != nil {
		return err
	}
	cleanup := func() {
		f.Close()
		_ = os.Remove(tmpFile)
	}

	packHasher := sha256.New()
	mw := io.MultiWriter(f, packHasher)

	// 16-byte DVP1 header.
	var header [PackHeaderSize]byte
	copy(header[0:4], PackMagic)
	binary.BigEndian.PutUint16(header[4:6], PackVersion)
	if _, err := mw.Write(header[:]); err != nil {
		cleanup()
		return err
	}

	offset := int64(PackHeaderSize)
	var chunks []meta.DataChunk
	var footerEntries []packFooterEntry
	var packedVersionIDs []string

	for _, pv := range batch {
		if err := ctx.Err(); err != nil {
			cleanup()
			return err
		}
		localFile := e.localPath(pv.LocalRelPath)
		raw, err := os.ReadFile(localFile)
		if err != nil {
			e.log.Warn("skipping missing local file during pack", "path", pv.NodePath, "err", err)
			continue
		}
		rawSum := sha256.Sum256(raw)
		rawSumHex := hex.EncodeToString(rawSum[:])

		payload, compAlg, err := crypto.CompressSmart(pv.NodeName, raw)
		if err != nil {
			cleanup()
			return err
		}
		nonce, ct, err := e.cipher.EncryptBlock(objectKey, 0, int64(len(raw)), payload)
		if err != nil {
			cleanup()
			return err
		}

		// Write nonce || ciphertext
		if _, err := mw.Write(nonce); err != nil {
			cleanup()
			return err
		}
		if _, err := mw.Write(ct); err != nil {
			cleanup()
			return err
		}
		cipherSize := int64(len(nonce) + len(ct))

		chunks = append(chunks, meta.DataChunk{
			VersionID:   pv.VersionID,
			ChunkIndex:  0,
			ObjectKey:   objectKey,
			Offset:      offset,
			RawSize:     int64(len(raw)),
			CipherSize:  cipherSize,
			Compression: compAlg,
			Nonce:       nonce,
			ChunkSHA256: rawSumHex,
		})
		footerEntries = append(footerEntries, packFooterEntry{
			VersionID:   pv.VersionID,
			NodePath:    pv.NodePath,
			Offset:      offset,
			RawSize:     int64(len(raw)),
			CipherSize:  cipherSize,
			Compression: compAlg,
			SHA256:      rawSumHex,
		})
		packedVersionIDs = append(packedVersionIDs, pv.VersionID)
		offset += cipherSize
	}

	if len(chunks) == 0 {
		cleanup()
		return nil
	}

	footerJSON, err := json.Marshal(footerEntries)
	if err != nil {
		cleanup()
		return err
	}
	if _, err := mw.Write(footerJSON); err != nil {
		cleanup()
		return err
	}
	var footerLen [4]byte
	binary.BigEndian.PutUint32(footerLen[:], uint32(len(footerJSON)))
	if _, err := mw.Write(footerLen[:]); err != nil {
		cleanup()
		return err
	}
	if _, err := mw.Write([]byte(PackFooterMagic)); err != nil {
		cleanup()
		return err
	}
	totalSize := offset + int64(len(footerJSON)) + 8

	if err := f.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpFile)
		return err
	}
	if err := os.Rename(tmpFile, stageFile); err != nil {
		_ = os.Remove(tmpFile)
		return err
	}

	packSHA := hex.EncodeToString(packHasher.Sum(nil))
	if err := e.store.InsertChunks(ctx, chunks); err != nil {
		return err
	}
	for _, vid := range packedVersionIDs {
		if err := e.store.UpdateVersionStorageMode(ctx, vid, meta.StorageModePack); err != nil {
			return err
		}
	}
	for _, b := range backends {
		if err := e.scheduleObjectUpload(ctx, b.ID, objectKey, meta.ObjectTypePack, totalSize, packSHA); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) chunkLargeVersion(ctx context.Context, pv meta.PendingVersion, backends []meta.RemoteBackend) error {
	localFile := e.localPath(pv.LocalRelPath)
	f, err := os.Open(localFile)
	if err != nil {
		e.log.Warn("skipping missing large local file", "path", pv.NodePath, "err", err)
		return nil
	}
	defer f.Close()

	chunkSize := e.cfg.Backup.ChunkSize
	if chunkSize <= 0 {
		chunkSize = 16 * 1024 * 1024
	}
	buf := make([]byte, chunkSize)

	type stagedChunk struct {
		chunk  meta.DataChunk
		sha256 string
	}
	var staged []stagedChunk

	for idx := 0; ; idx++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := io.ReadFull(f, buf)
		if readErr == io.EOF {
			break
		}
		if readErr != nil && readErr != io.ErrUnexpectedEOF {
			return readErr
		}
		raw := buf[:n]
		rawSum := sha256.Sum256(raw)
		rawSumHex := hex.EncodeToString(rawSum[:])

		objectKey := fmt.Sprintf("chunks/%s_%04d.enc", pv.VersionID, idx)
		payload, compAlg, err := crypto.CompressSmart(pv.NodeName, raw)
		if err != nil {
			return err
		}
		nonce, ct, err := e.cipher.EncryptBlock(objectKey, idx, int64(len(raw)), payload)
		if err != nil {
			return err
		}

		stageFile := e.stagePath(objectKey)
		if err := os.MkdirAll(filepath.Dir(stageFile), 0o755); err != nil {
			return err
		}
		data := append(bytes.Clone(nonce), ct...)
		objSum := sha256.Sum256(data)
		tmpFile := stageFile + ".tmp"
		if err := os.WriteFile(tmpFile, data, 0o600); err != nil {
			return err
		}
		if err := os.Rename(tmpFile, stageFile); err != nil {
			_ = os.Remove(tmpFile)
			return err
		}

		staged = append(staged, stagedChunk{
			chunk: meta.DataChunk{
				VersionID:   pv.VersionID,
				ChunkIndex:  idx,
				ObjectKey:   objectKey,
				Offset:      0,
				RawSize:     int64(len(raw)),
				CipherSize:  int64(len(data)),
				Compression: compAlg,
				Nonce:       nonce,
				ChunkSHA256: rawSumHex,
			},
			sha256: hex.EncodeToString(objSum[:]),
		})

		if readErr == io.ErrUnexpectedEOF {
			break
		}
	}

	if len(staged) == 0 {
		return nil
	}
	chunks := make([]meta.DataChunk, len(staged))
	for i, s := range staged {
		chunks[i] = s.chunk
	}
	if err := e.store.InsertChunks(ctx, chunks); err != nil {
		return err
	}
	if err := e.store.UpdateVersionStorageMode(ctx, pv.VersionID, meta.StorageModeChunked); err != nil {
		return err
	}
	for _, b := range backends {
		for _, s := range staged {
			if err := e.scheduleObjectUpload(ctx, b.ID, s.chunk.ObjectKey, meta.ObjectTypeChunk, s.chunk.CipherSize, s.sha256); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *Engine) scheduleObjectUpload(ctx context.Context, backendID, objectKey, objectType string, size int64, sha256Hex string) error {
	if err := e.store.UpsertRemoteObject(ctx, &meta.RemoteObject{
		BackendID:  backendID,
		ObjectKey:  objectKey,
		ObjectType: objectType,
		Size:       size,
		SHA256:     sha256Hex,
		SyncState:  meta.SyncPending,
	}); err != nil {
		return err
	}
	payloadBytes, _ := json.Marshal(uploadObjectPayload{
		BackendID:  backendID,
		ObjectKey:  objectKey,
		ObjectType: objectType,
		Size:       size,
		SHA256:     sha256Hex,
	})
	dedupe := "upload:" + backendID + ":" + objectKey
	_, _, err := e.store.EnqueueJob(ctx, meta.JobTypeUploadObject, dedupe, string(payloadBytes), 5)
	return err
}

func (e *Engine) scheduleMirrorUpload(ctx context.Context, backendID string, pv meta.PendingVersion) error {
	objKey := "mirror:" + pv.VersionID
	if err := e.store.UpsertRemoteObject(ctx, &meta.RemoteObject{
		BackendID:  backendID,
		ObjectKey:  objKey,
		ObjectType: meta.ObjectTypeMirror,
		Size:       pv.Size,
		SHA256:     pv.SHA256,
		SyncState:  meta.SyncPending,
	}); err != nil {
		return err
	}
	payloadBytes, _ := json.Marshal(uploadMirrorPayload{
		BackendID:    backendID,
		VersionID:    pv.VersionID,
		ObjectKey:    objKey,
		NodePath:     pv.NodePath,
		LocalRelPath: pv.LocalRelPath,
		Size:         pv.Size,
		SHA256:       pv.SHA256,
	})
	dedupe := "mirror:" + backendID + ":" + pv.VersionID
	_, _, err := e.store.EnqueueJob(ctx, meta.JobTypeUploadMirror, dedupe, string(payloadBytes), 5)
	return err
}

func (e *Engine) restageObjectFromPeer(ctx context.Context, objectKey, stageFile string) error {
	cands, err := e.store.GetSyncedRemoteObjectsByKey(ctx, objectKey)
	if err != nil {
		return err
	}
	if len(cands) == 0 {
		return fmt.Errorf("no synced peer backend holds %s", objectKey)
	}
	if err := os.MkdirAll(filepath.Dir(stageFile), 0o755); err != nil {
		return err
	}
	var lastErr error
	for _, c := range cands {
		drv, err := e.backends.GetDriverFromCandidate(c)
		if err != nil {
			lastErr = err
			continue
		}
		rc, err := drv.GetRange(ctx, c.ObjectKey, c.RemoteRef, 0, 0)
		if err != nil {
			lastErr = err
			continue
		}
		tmp := stageFile + ".restage"
		out, err := os.Create(tmp)
		if err != nil {
			rc.Close()
			return err
		}
		_, copyErr := io.Copy(out, rc)
		rc.Close()
		closeErr := out.Close()
		if copyErr != nil || closeErr != nil {
			_ = os.Remove(tmp)
			if copyErr != nil {
				lastErr = copyErr
			} else {
				lastErr = closeErr
			}
			continue
		}
		if err := os.Rename(tmp, stageFile); err != nil {
			_ = os.Remove(tmp)
			return err
		}
		return nil
	}
	return lastErr
}

// Keep unused import check satisfied in case config helpers are referenced cleanly.
var _ = config.Default
