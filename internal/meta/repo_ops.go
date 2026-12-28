package meta

import (
	"context"
	"database/sql"
	"fmt"
	"path"
	"strings"
	"time"
)

// EvictCandidate represents a HOT, unpinned file ordered by LRU (atime ASC).
type EvictCandidate struct {
	NodeID       string
	NodePath     string
	VersionID    string
	VersionNo    int
	Size         int64
	LocalRelPath string
	Atime        time.Time
}

// TrashEntry represents a soft-deleted node that can still be restored or purged by GC.
type TrashEntry struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	OriginalPath string    `json:"original_path"`
	IsDir        bool      `json:"is_dir"`
	Size         int64     `json:"size"`
	VersionNo    int       `json:"version_no"`
	DeletedAt    time.Time `json:"deleted_at"`
}

// PackUsage summarizes live vs total bytes inside a remote pack object for compaction decisions.
type PackUsage struct {
	ObjectKey  string
	TotalBytes int64
	LiveBytes  int64
	LiveChunks int
	DeadRatio  float64
}

// VerifyTarget holds a remote object and its owning enabled backend metadata for integrity scrubbing.
type VerifyTarget struct {
	RemoteObject
	BackendName     string
	DriverType      string
	Layout          string
	EncryptedConfig string
}

// ListEvictableHotFiles returns unpinned, non-deleted HOT files ordered by LRU (atime ASC, size DESC).
func (s *Store) ListEvictableHotFiles(ctx context.Context) ([]EvictCandidate, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT n.id, n.path, v.id, v.version_no, v.size, v.local_rel_path, n.atime
		FROM nodes n
		JOIN file_versions v ON v.id = n.current_version_id
		WHERE n.is_dir = 0
		  AND n.deleted_at IS NULL
		  AND n.pinned = 0
		  AND v.local_state = ?
		ORDER BY n.atime ASC, v.size DESC
	`, LocalStateHot)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []EvictCandidate
	for rows.Next() {
		var c EvictCandidate
		if err := rows.Scan(&c.NodeID, &c.NodePath, &c.VersionID, &c.VersionNo, &c.Size, &c.LocalRelPath, &c.Atime); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListTrashNodes lists soft-deleted file nodes (newest deleted first).
func (s *Store) ListTrashNodes(ctx context.Context, limit int) ([]TrashEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT n.id, n.name, n.path, n.is_dir, COALESCE(v.size, 0), COALESCE(v.version_no, 0), n.deleted_at
		FROM nodes n
		LEFT JOIN file_versions v ON v.id = n.current_version_id
		WHERE n.deleted_at IS NOT NULL AND n.is_dir = 0
		ORDER BY n.deleted_at DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []TrashEntry
	for rows.Next() {
		var e TrashEntry
		var rawPath string
		var isDir int
		if err := rows.Scan(&e.ID, &e.Name, &rawPath, &isDir, &e.Size, &e.VersionNo, &e.DeletedAt); err != nil {
			return nil, err
		}
		e.IsDir = isDir == 1
		e.OriginalPath = stripDeletedSuffix(rawPath, e.ID)
		out = append(out, e)
	}
	return out, rows.Err()
}

func stripDeletedSuffix(p, id string) string {
	suffix := ".deleted." + id
	if strings.HasSuffix(p, suffix) {
		return strings.TrimSuffix(p, suffix)
	}
	if idx := strings.Index(p, ".deleted."); idx > 0 {
		return p[:idx]
	}
	return p
}

// RestoreTrashNode restores a soft-deleted file node back into the active VFS tree (marking current version COLD
// if not present on disk). If the original path is occupied, appends a _restored suffix.
func (s *Store) RestoreTrashNode(ctx context.Context, nodeID string) (*Node, error) {
	node, err := s.GetNodeByID(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	if node.DeletedAt == nil {
		return node, nil
	}
	origPath := CleanPath(stripDeletedSuffix(node.Path, node.ID))
	targetPath := origPath
	if _, err := s.GetNodeByPath(ctx, targetPath); err == nil {
		ext := path.Ext(origPath)
		base := strings.TrimSuffix(origPath, ext)
		targetPath = CleanPath(fmt.Sprintf("%s_restored_%d%s", base, time.Now().Unix(), ext))
	}

	parent, err := s.EnsureDirChain(ctx, path.Dir(targetPath))
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `
		UPDATE nodes
		SET parent_id = ?, name = ?, path = ?, deleted_at = NULL, mtime = ?, atime = ?
		WHERE id = ?
	`, parent.ID, path.Base(targetPath), targetPath, now, now, node.ID); err != nil {
		return nil, err
	}
	if node.CurrentVersionID != "" {
		if _, err := tx.ExecContext(ctx, `
			UPDATE file_versions SET local_state = ?, local_rel_path = ? WHERE id = ?
		`, LocalStateCold, RelPath(targetPath), node.CurrentVersionID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetNodeByID(ctx, node.ID)
}

// PurgeExpiredVersionsAndTrash deletes expired soft-deleted nodes (older than trashRetentionDays)
// and prunes non-current file versions beyond keepLastVersions. Associated data_chunks are removed.
func (s *Store) PurgeExpiredVersionsAndTrash(ctx context.Context, trashRetentionDays int, keepLastVersions int) (purgedNodes int, purgedVersions int, err error) {
	if keepLastVersions < 1 {
		keepLastVersions = 1
	}
	cutoff := time.Now().UTC().Add(-time.Duration(trashRetentionDays) * 24 * time.Hour)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()

	// 1. Collect expired soft-deleted nodes.
	var expiredNodeIDs []string
	rows, err := tx.QueryContext(ctx, `
		SELECT id FROM nodes WHERE deleted_at IS NOT NULL AND deleted_at <= ?
	`, cutoff)
	if err != nil {
		return 0, 0, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, 0, err
		}
		expiredNodeIDs = append(expiredNodeIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}

	for _, nid := range expiredNodeIDs {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM data_chunks WHERE version_id IN (SELECT id FROM file_versions WHERE node_id = ?)
		`, nid); err != nil {
			return 0, 0, err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM file_versions WHERE node_id = ?`, nid)
		if err != nil {
			return 0, 0, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			purgedVersions += int(n)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM nodes WHERE id = ?`, nid); err != nil {
			return 0, 0, err
		}
		purgedNodes++
	}

	// 2. Prune historical non-current versions beyond keepLastVersions per active node.
	var staleVersionIDs []string
	vRows, err := tx.QueryContext(ctx, `
		SELECT v.id
		FROM file_versions v
		JOIN nodes n ON n.id = v.node_id
		WHERE n.deleted_at IS NULL
		  AND v.id != COALESCE(n.current_version_id, '')
		  AND (
			SELECT COUNT(*) FROM file_versions v2
			WHERE v2.node_id = v.node_id AND v2.version_no > v.version_no
		  ) >= ?
	`, keepLastVersions)
	if err != nil {
		return 0, 0, err
	}
	for vRows.Next() {
		var vid string
		if err := vRows.Scan(&vid); err != nil {
			vRows.Close()
			return 0, 0, err
		}
		staleVersionIDs = append(staleVersionIDs, vid)
	}
	vRows.Close()
	if err := vRows.Err(); err != nil {
		return 0, 0, err
	}

	for _, vid := range staleVersionIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM data_chunks WHERE version_id = ?`, vid); err != nil {
			return 0, 0, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM file_versions WHERE id = ?`, vid); err != nil {
			return 0, 0, err
		}
		purgedVersions++
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	return purgedNodes, purgedVersions, nil
}

// ListOrphanRemoteObjects returns remote_objects that are no longer referenced by any data_chunks or file_versions.
func (s *Store) ListOrphanRemoteObjects(ctx context.Context) ([]RemoteObject, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT ro.id, ro.backend_id, ro.object_key, ro.object_type, ro.remote_ref, ro.size, ro.sha256, ro.sync_state, ro.verified_at, ro.created_at
		FROM remote_objects ro
		WHERE (
			ro.object_type IN (?, ?)
			AND NOT EXISTS (SELECT 1 FROM data_chunks c WHERE c.object_key = ro.object_key)
		) OR (
			ro.object_type = ?
			AND NOT EXISTS (SELECT 1 FROM file_versions v WHERE 'mirror:' || v.id = ro.object_key)
		)
	`, ObjectTypePack, ObjectTypeChunk, ObjectTypeMirror)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []RemoteObject
	for rows.Next() {
		var ro RemoteObject
		var verifiedAt sql.NullTime
		if err := rows.Scan(&ro.ID, &ro.BackendID, &ro.ObjectKey, &ro.ObjectType, &ro.RemoteRef, &ro.Size, &ro.SHA256, &ro.SyncState, &verifiedAt, &ro.CreatedAt); err != nil {
			return nil, err
		}
		if verifiedAt.Valid {
			t := verifiedAt.Time
			ro.VerifiedAt = &t
		}
		out = append(out, ro)
	}
	return out, rows.Err()
}

func (s *Store) DeleteRemoteObjectByID(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM remote_objects WHERE id = ?`, id)
	return err
}

// ListPackUsageStats computes live chunk bytes vs pack file total size for every active pack object.
func (s *Store) ListPackUsageStats(ctx context.Context) ([]PackUsage, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			c.object_key,
			COALESCE(MAX(ro.size), 0) AS total_bytes,
			COALESCE(SUM(c.cipher_size), 0) AS live_bytes,
			COUNT(c.id) AS live_chunks
		FROM data_chunks c
		JOIN remote_objects ro ON ro.object_key = c.object_key AND ro.object_type = ? AND ro.sync_state = ?
		GROUP BY c.object_key
	`, ObjectTypePack, SyncSynced)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []PackUsage
	for rows.Next() {
		var u PackUsage
		if err := rows.Scan(&u.ObjectKey, &u.TotalBytes, &u.LiveBytes, &u.LiveChunks); err != nil {
			return nil, err
		}
		if u.TotalBytes > 0 {
			// Subtract small pack header/footer overhead (~128B) before computing dead ratio so tiny single-file packs don't false-trigger.
			effectiveTotal := u.TotalBytes
			if effectiveTotal > 128 {
				effectiveTotal -= 128
			}
			if effectiveTotal > u.LiveBytes {
				u.DeadRatio = float64(effectiveTotal-u.LiveBytes) / float64(effectiveTotal)
			}
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) ListChunksByObjectKey(ctx context.Context, objectKey string) ([]DataChunk, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, version_id, chunk_index, object_key, offset, raw_size, cipher_size, compression, nonce, chunk_sha256
		FROM data_chunks
		WHERE object_key = ?
		ORDER BY offset ASC
	`, objectKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DataChunk
	for rows.Next() {
		var ch DataChunk
		if err := rows.Scan(&ch.ID, &ch.VersionID, &ch.ChunkIndex, &ch.ObjectKey, &ch.Offset, &ch.RawSize, &ch.CipherSize, &ch.Compression, &ch.Nonce, &ch.ChunkSHA256); err != nil {
			return nil, err
		}
		out = append(out, ch)
	}
	return out, rows.Err()
}

func (s *Store) ListRemoteObjectsByKey(ctx context.Context, objectKey string) ([]RemoteObject, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, backend_id, object_key, object_type, remote_ref, size, sha256, sync_state, verified_at, created_at
		FROM remote_objects WHERE object_key = ?
	`, objectKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RemoteObject
	for rows.Next() {
		var ro RemoteObject
		var verifiedAt sql.NullTime
		if err := rows.Scan(&ro.ID, &ro.BackendID, &ro.ObjectKey, &ro.ObjectType, &ro.RemoteRef, &ro.Size, &ro.SHA256, &ro.SyncState, &verifiedAt, &ro.CreatedAt); err != nil {
			return nil, err
		}
		if verifiedAt.Valid {
			t := verifiedAt.Time
			ro.VerifiedAt = &t
		}
		out = append(out, ro)
	}
	return out, rows.Err()
}

// RemapChunksAtomically updates multiple data_chunks rows to point to a newly compacted packfile.
func (s *Store) RemapChunksAtomically(ctx context.Context, updated []DataChunk) error {
	if len(updated) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `
		UPDATE data_chunks
		SET object_key = ?, offset = ?, cipher_size = ?, compression = ?, nonce = ?
		WHERE id = ?
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, ch := range updated {
		if _, err := stmt.ExecContext(ctx, ch.ObjectKey, ch.Offset, ch.CipherSize, ch.Compression, ch.Nonce, ch.ID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListRemoteObjectsForVerify lists remote objects across enabled backends ordered by oldest verification first.
func (s *Store) ListRemoteObjectsForVerify(ctx context.Context, limit int) ([]VerifyTarget, error) {
	if limit <= 0 || limit > 2000 {
		limit = 500
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT ro.id, ro.backend_id, ro.object_key, ro.object_type, ro.remote_ref, ro.size, ro.sha256, ro.sync_state, ro.verified_at, ro.created_at,
		       b.name, b.driver_type, b.layout, b.encrypted_config
		FROM remote_objects ro
		JOIN remote_backends b ON b.id = ro.backend_id
		WHERE b.enabled = 1
		ORDER BY CASE WHEN ro.verified_at IS NULL THEN 0 ELSE 1 END ASC, ro.verified_at ASC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []VerifyTarget
	for rows.Next() {
		var vt VerifyTarget
		var verifiedAt sql.NullTime
		if err := rows.Scan(
			&vt.ID, &vt.BackendID, &vt.ObjectKey, &vt.ObjectType, &vt.RemoteRef, &vt.Size, &vt.SHA256, &vt.SyncState, &verifiedAt, &vt.CreatedAt,
			&vt.BackendName, &vt.DriverType, &vt.Layout, &vt.EncryptedConfig,
		); err != nil {
			return nil, err
		}
		if verifiedAt.Valid {
			t := verifiedAt.Time
			vt.VerifiedAt = &t
		}
		out = append(out, vt)
	}
	return out, rows.Err()
}

func (s *Store) UpdateRemoteObjectVerifyState(ctx context.Context, id, syncState string, verifiedAt *time.Time) error {
	var v any
	if verifiedAt != nil {
		v = *verifiedAt
	}
	_, err := s.db.ExecContext(ctx, `UPDATE remote_objects SET sync_state = ?, verified_at = ? WHERE id = ?`, syncState, v, id)
	return err
}
