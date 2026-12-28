package meta

import (
	"context"
	"database/sql"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"
)

func (s *Store) GetNodeByPath(ctx context.Context, p string) (*Node, error) {
	cp := CleanPath(p)
	return s.scanNode(s.db.QueryRowContext(ctx, `
		SELECT id, COALESCE(parent_id, ''), name, path, is_dir, COALESCE(current_version_id, ''),
		       pinned, deleted_at, mtime, atime, created_at
		FROM nodes
		WHERE path = ? AND deleted_at IS NULL
	`, cp))
}

func (s *Store) GetNodeByID(ctx context.Context, id string) (*Node, error) {
	return s.scanNode(s.db.QueryRowContext(ctx, `
		SELECT id, COALESCE(parent_id, ''), name, path, is_dir, COALESCE(current_version_id, ''),
		       pinned, deleted_at, mtime, atime, created_at
		FROM nodes
		WHERE id = ?
	`, id))
}

func (s *Store) scanNode(row *sql.Row) (*Node, error) {
	var n Node
	var isDir, pinned int
	var deletedAt sql.NullTime
	if err := row.Scan(&n.ID, &n.ParentID, &n.Name, &n.Path, &isDir, &n.CurrentVersionID,
		&pinned, &deletedAt, &n.Mtime, &n.Atime, &n.CreatedAt); err != nil {
		if err == sql.ErrNoRows {
			return nil, ErrNotFound
		}
		return nil, err
	}
	n.IsDir = isDir == 1
	n.Pinned = pinned == 1
	if deletedAt.Valid {
		t := deletedAt.Time
		n.DeletedAt = &t
	}
	return &n, nil
}

// EnsureDirChain ensures every directory component in dirPath exists and returns the leaf directory Node.
func (s *Store) EnsureDirChain(ctx context.Context, dirPath string) (*Node, error) {
	cp := CleanPath(dirPath)
	if cp == "/" {
		return s.GetNodeByPath(ctx, "/")
	}

	parts := strings.Split(strings.TrimPrefix(cp, "/"), "/")
	parentID := "root"
	curPath := ""
	now := time.Now().UTC()

	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			continue
		}
		curPath += "/" + part
		existing, err := s.GetNodeByPath(ctx, curPath)
		if err == nil {
			if !existing.IsDir {
				return nil, fmt.Errorf("path component %q exists and is a file", curPath)
			}
			parentID = existing.ID
			continue
		}
		if err != ErrNotFound {
			return nil, err
		}

		// Reclaim soft-deleted path constraint by renaming old deleted node path.
		_, _ = s.db.ExecContext(ctx, `
			UPDATE nodes SET path = path || '.deleted.' || id
			WHERE path = ? AND deleted_at IS NOT NULL
		`, curPath)

		id := uuid.NewString()
		_, err = s.db.ExecContext(ctx, `
			INSERT INTO nodes (id, parent_id, name, path, is_dir, pinned, mtime, atime, created_at)
			VALUES (?, ?, ?, ?, 1, 0, ?, ?, ?)
		`, id, parentID, part, curPath, now, now, now)
		if err != nil {
			// Handle concurrent creation gracefully.
			existing, gerr := s.GetNodeByPath(ctx, curPath)
			if gerr == nil && existing.IsDir {
				parentID = existing.ID
				continue
			}
			return nil, err
		}
		parentID = id
	}
	return s.GetNodeByID(ctx, parentID)
}

// UpsertFileVersion inserts a new immutable version for the file at filePath and points current_version_id to it.
func (s *Store) UpsertFileVersion(ctx context.Context, filePath string, size int64, sha256Hex string, localRelPath string, mtime time.Time) (*Node, *FileVersion, error) {
	cp := CleanPath(filePath)
	if cp == "/" {
		return nil, nil, fmt.Errorf("cannot write file at root path")
	}
	parentDir := path.Dir(cp)
	name := path.Base(cp)
	parent, err := s.EnsureDirChain(ctx, parentDir)
	if err != nil {
		return nil, nil, err
	}

	if mtime.IsZero() {
		mtime = time.Now().UTC()
	} else {
		mtime = mtime.UTC()
	}
	now := time.Now().UTC()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()

	var nodeID string
	var isDir int
	err = tx.QueryRowContext(ctx, `SELECT id, is_dir FROM nodes WHERE path = ? AND deleted_at IS NULL`, cp).Scan(&nodeID, &isDir)
	if err == sql.ErrNoRows {
		// Free UNIQUE(path) if a soft-deleted node previously occupied this path.
		if _, err := tx.ExecContext(ctx, `
			UPDATE nodes SET path = path || '.deleted.' || id
			WHERE path = ? AND deleted_at IS NOT NULL
		`, cp); err != nil {
			return nil, nil, err
		}
		nodeID = uuid.NewString()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO nodes (id, parent_id, name, path, is_dir, pinned, mtime, atime, created_at)
			VALUES (?, ?, ?, ?, 0, 0, ?, ?, ?)
		`, nodeID, parent.ID, name, cp, mtime, now, now); err != nil {
			return nil, nil, err
		}
	} else if err != nil {
		return nil, nil, err
	} else if isDir == 1 {
		return nil, nil, fmt.Errorf("cannot overwrite directory %q with file", cp)
	}

	var maxVer int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version_no), 0) FROM file_versions WHERE node_id = ?`, nodeID).Scan(&maxVer); err != nil {
		return nil, nil, err
	}

	verID := uuid.NewString()
	ver := &FileVersion{
		ID:           verID,
		NodeID:       nodeID,
		VersionNo:    maxVer + 1,
		Size:         size,
		SHA256:       sha256Hex,
		LocalState:   LocalStateHot,
		LocalRelPath: localRelPath,
		StorageMode:  StorageModePending,
		CreatedAt:    now,
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO file_versions (id, node_id, version_no, size, sha256, local_state, local_rel_path, storage_mode, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, ver.ID, ver.NodeID, ver.VersionNo, ver.Size, ver.SHA256, ver.LocalState, ver.LocalRelPath, ver.StorageMode, ver.CreatedAt); err != nil {
		return nil, nil, err
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE nodes SET current_version_id = ?, mtime = ?, atime = ? WHERE id = ?
	`, ver.ID, mtime, now, nodeID); err != nil {
		return nil, nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	node, err := s.GetNodeByID(ctx, nodeID)
	if err != nil {
		return nil, nil, err
	}
	return node, ver, nil
}

// ListChildren returns all active child entries under dirPath with current version info and replica summary.
func (s *Store) ListChildren(ctx context.Context, dirPath string) ([]NodeEntry, error) {
	parent, err := s.GetNodeByPath(ctx, dirPath)
	if err != nil {
		return nil, err
	}
	if !parent.IsDir {
		return nil, fmt.Errorf("%q is not a directory", dirPath)
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT n.id, COALESCE(n.parent_id, ''), n.name, n.path, n.is_dir, COALESCE(n.current_version_id, ''),
		       n.pinned, n.mtime, n.atime, n.created_at,
		       COALESCE(v.size, 0), COALESCE(v.sha256, ''), COALESCE(v.version_no, 0),
		       COALESCE(v.local_state, ''), COALESCE(v.storage_mode, ''), COALESCE(v.local_rel_path, '')
		FROM nodes n
		LEFT JOIN file_versions v ON v.id = n.current_version_id
		WHERE n.parent_id = ? AND n.deleted_at IS NULL
		ORDER BY n.is_dir DESC, n.name ASC
	`, parent.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var entries []NodeEntry
	for rows.Next() {
		var e NodeEntry
		var isDir, pinned int
		if err := rows.Scan(
			&e.ID, &e.ParentID, &e.Name, &e.Path, &isDir, &e.CurrentVersionID,
			&pinned, &e.Mtime, &e.Atime, &e.CreatedAt,
			&e.Size, &e.SHA256, &e.VersionNo, &e.LocalState, &e.StorageMode, &e.LocalRelPath,
		); err != nil {
			return nil, err
		}
		e.IsDir = isDir == 1
		e.Pinned = pinned == 1
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Populate replica status for files.
	for i := range entries {
		if !entries[i].IsDir && entries[i].CurrentVersionID != "" {
			replicas, err := s.GetVersionReplicas(ctx, entries[i].CurrentVersionID)
			if err != nil {
				return nil, err
			}
			entries[i].Replicas = replicas
			synced := 0
			for _, r := range replicas {
				if r.SyncState == SyncSynced {
					synced++
				}
			}
			entries[i].SyncedCount = synced
		}
	}
	return entries, nil
}

// MoveNode atomically renames/moves a node and all its descendants (if directory).
func (s *Store) MoveNode(ctx context.Context, srcPath, dstPath string) error {
	src := CleanPath(srcPath)
	dst := CleanPath(dstPath)
	if src == "/" || dst == "/" {
		return fmt.Errorf("cannot move root directory")
	}
	if src == dst {
		return nil
	}
	if strings.HasPrefix(dst, src+"/") {
		return fmt.Errorf("cannot move directory into itself")
	}

	node, err := s.GetNodeByPath(ctx, src)
	if err != nil {
		return err
	}
	dstParent, err := s.EnsureDirChain(ctx, path.Dir(dst))
	if err != nil {
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Free existing destination path if occupied by a soft-deleted node.
	if _, err := tx.ExecContext(ctx, `
		UPDATE nodes SET path = path || '.deleted.' || id
		WHERE path = ? AND deleted_at IS NOT NULL
	`, dst); err != nil {
		return err
	}
	// If an active file exists at dst, soft-delete it so rename overwrites like POSIX/WebDAV.
	now := time.Now().UTC()
	var existingID string
	var existingDir int
	err = tx.QueryRowContext(ctx, `SELECT id, is_dir FROM nodes WHERE path = ? AND deleted_at IS NULL`, dst).Scan(&existingID, &existingDir)
	if err == nil {
		if existingDir == 1 {
			return fmt.Errorf("destination %q is an existing directory", dst)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE nodes SET deleted_at = ?, path = path || '.deleted.' || id WHERE id = ?
		`, now, existingID); err != nil {
			return err
		}
	} else if err != sql.ErrNoRows {
		return err
	}

	dstName := path.Base(dst)
	if _, err := tx.ExecContext(ctx, `
		UPDATE nodes SET parent_id = ?, name = ?, path = ?, mtime = ? WHERE id = ?
	`, dstParent.ID, dstName, dst, now, node.ID); err != nil {
		return err
	}
	if node.CurrentVersionID != "" {
		if _, err := tx.ExecContext(ctx, `
			UPDATE file_versions SET local_rel_path = ? WHERE id = ?
		`, RelPath(dst), node.CurrentVersionID); err != nil {
			return err
		}
	}

	if node.IsDir {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, path, COALESCE(current_version_id, '') FROM nodes
			WHERE path LIKE ? AND deleted_at IS NULL
		`, src+"/%")
		if err != nil {
			return err
		}
		type desc struct {
			id      string
			oldPath string
			verID   string
		}
		var descs []desc
		for rows.Next() {
			var d desc
			if err := rows.Scan(&d.id, &d.oldPath, &d.verID); err != nil {
				rows.Close()
				return err
			}
			descs = append(descs, d)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, d := range descs {
			newPath := dst + strings.TrimPrefix(d.oldPath, src)
			if _, err := tx.ExecContext(ctx, `UPDATE nodes SET path = ? WHERE id = ?`, newPath, d.id); err != nil {
				return err
			}
			if d.verID != "" {
				if _, err := tx.ExecContext(ctx, `UPDATE file_versions SET local_rel_path = ? WHERE id = ?`, RelPath(newPath), d.verID); err != nil {
					return err
				}
			}
		}
	}

	return tx.Commit()
}

// SoftDeleteNode marks a node and its descendants as deleted while preserving versions for recovery.
func (s *Store) SoftDeleteNode(ctx context.Context, p string) error {
	cp := CleanPath(p)
	if cp == "/" {
		return fmt.Errorf("cannot delete root directory")
	}
	node, err := s.GetNodeByPath(ctx, cp)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if node.IsDir {
		if _, err := tx.ExecContext(ctx, `
			UPDATE nodes SET deleted_at = ?, path = path || '.deleted.' || id
			WHERE path LIKE ? AND deleted_at IS NULL
		`, now, cp+"/%"); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE nodes SET deleted_at = ?, path = path || '.deleted.' || id
		WHERE id = ?
	`, now, node.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) SetPinned(ctx context.Context, nodeID string, pinned bool) error {
	p := 0
	if pinned {
		p = 1
	}
	res, err := s.db.ExecContext(ctx, `UPDATE nodes SET pinned = ? WHERE id = ?`, p, nodeID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UpdateAtime(ctx context.Context, nodeID string, t time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE nodes SET atime = ? WHERE id = ?`, t.UTC(), nodeID)
	return err
}

func (s *Store) UpdateLocalState(ctx context.Context, versionID string, state string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE file_versions SET local_state = ? WHERE id = ?`, state, versionID)
	return err
}

func (s *Store) UpdateVersionStorageMode(ctx context.Context, versionID string, mode string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE file_versions SET storage_mode = ? WHERE id = ?`, mode, versionID)
	return err
}

func (s *Store) SetCurrentVersion(ctx context.Context, nodeID, versionID string, mtime time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE nodes SET current_version_id = ?, mtime = ?, atime = ? WHERE id = ?
	`, versionID, mtime.UTC(), time.Now().UTC(), nodeID)
	return err
}

func (s *Store) GetVersionByID(ctx context.Context, versionID string) (*FileVersion, error) {
	var v FileVersion
	err := s.db.QueryRowContext(ctx, `
		SELECT id, node_id, version_no, size, sha256, local_state, local_rel_path, storage_mode, created_at
		FROM file_versions WHERE id = ?
	`, versionID).Scan(&v.ID, &v.NodeID, &v.VersionNo, &v.Size, &v.SHA256, &v.LocalState, &v.LocalRelPath, &v.StorageMode, &v.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	replicas, err := s.GetVersionReplicas(ctx, v.ID)
	if err == nil {
		v.Replicas = replicas
	}
	return &v, nil
}

func (s *Store) ListVersionsByNode(ctx context.Context, nodeID string) ([]FileVersion, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, node_id, version_no, size, sha256, local_state, local_rel_path, storage_mode, created_at
		FROM file_versions
		WHERE node_id = ?
		ORDER BY version_no DESC
	`, nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var vers []FileVersion
	for rows.Next() {
		var v FileVersion
		if err := rows.Scan(&v.ID, &v.NodeID, &v.VersionNo, &v.Size, &v.SHA256, &v.LocalState, &v.LocalRelPath, &v.StorageMode, &v.CreatedAt); err != nil {
			return nil, err
		}
		vers = append(vers, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range vers {
		replicas, err := s.GetVersionReplicas(ctx, vers[i].ID)
		if err != nil {
			return nil, err
		}
		vers[i].Replicas = replicas
	}
	return vers, nil
}

func (s *Store) InsertChunks(ctx context.Context, chunks []DataChunk) error {
	if len(chunks) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO data_chunks (id, version_id, chunk_index, object_key, offset, raw_size, cipher_size, compression, nonce, chunk_sha256)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, ch := range chunks {
		id := ch.ID
		if id == "" {
			id = uuid.NewString()
		}
		if _, err := stmt.ExecContext(ctx, id, ch.VersionID, ch.ChunkIndex, ch.ObjectKey, ch.Offset, ch.RawSize, ch.CipherSize, ch.Compression, ch.Nonce, ch.ChunkSHA256); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) GetChunksByVersion(ctx context.Context, versionID string) ([]DataChunk, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, version_id, chunk_index, object_key, offset, raw_size, cipher_size, compression, nonce, chunk_sha256
		FROM data_chunks
		WHERE version_id = ?
		ORDER BY chunk_index ASC
	`, versionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var chunks []DataChunk
	for rows.Next() {
		var ch DataChunk
		if err := rows.Scan(&ch.ID, &ch.VersionID, &ch.ChunkIndex, &ch.ObjectKey, &ch.Offset, &ch.RawSize, &ch.CipherSize, &ch.Compression, &ch.Nonce, &ch.ChunkSHA256); err != nil {
			return nil, err
		}
		chunks = append(chunks, ch)
	}
	return chunks, rows.Err()
}

// ListPendingVersions returns HOT versions that have not yet been packed/chunked into data_chunks.
func (s *Store) ListPendingVersions(ctx context.Context, smallThreshold int64, smallOnly bool) ([]PendingVersion, error) {
	op := "<"
	if !smallOnly {
		op = ">="
	}
	query := fmt.Sprintf(`
		SELECT v.id, v.node_id, n.path, n.name, v.size, v.sha256, v.local_rel_path, v.storage_mode
		FROM file_versions v
		JOIN nodes n ON n.id = v.node_id
		WHERE v.local_state = ?
		  AND v.storage_mode = ?
		  AND v.size %s ?
		  AND n.deleted_at IS NULL
		  AND NOT EXISTS (SELECT 1 FROM data_chunks c WHERE c.version_id = v.id)
		ORDER BY v.created_at ASC
	`, op)
	rows, err := s.db.QueryContext(ctx, query, LocalStateHot, StorageModePending, smallThreshold)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []PendingVersion
	for rows.Next() {
		var pv PendingVersion
		if err := rows.Scan(&pv.VersionID, &pv.NodeID, &pv.NodePath, &pv.NodeName, &pv.Size, &pv.SHA256, &pv.LocalRelPath, &pv.StorageMode); err != nil {
			return nil, err
		}
		out = append(out, pv)
	}
	return out, rows.Err()
}

// ListHotVersionsMissingMirror returns HOT versions lacking a remote_objects row on the given mirror backend.
func (s *Store) ListHotVersionsMissingMirror(ctx context.Context, backendID string) ([]PendingVersion, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT v.id, v.node_id, n.path, n.name, v.size, v.sha256, v.local_rel_path, v.storage_mode
		FROM file_versions v
		JOIN nodes n ON n.id = v.node_id
		WHERE v.local_state = ?
		  AND n.deleted_at IS NULL
		  AND NOT EXISTS (
			SELECT 1 FROM remote_objects ro
			WHERE ro.backend_id = ? AND ro.object_key = 'mirror:' || v.id
		  )
		ORDER BY v.created_at ASC
	`, LocalStateHot, backendID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []PendingVersion
	for rows.Next() {
		var pv PendingVersion
		if err := rows.Scan(&pv.VersionID, &pv.NodeID, &pv.NodePath, &pv.NodeName, &pv.Size, &pv.SHA256, &pv.LocalRelPath, &pv.StorageMode); err != nil {
			return nil, err
		}
		out = append(out, pv)
	}
	return out, rows.Err()
}

// ListChunkedObjectKeysMissingOnBackend returns distinct pack/chunk object keys missing on a PACK_ENC backend.
func (s *Store) ListChunkedObjectKeysMissingOnBackend(ctx context.Context, backendID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT c.object_key
		FROM data_chunks c
		WHERE NOT EXISTS (
			SELECT 1 FROM remote_objects ro
			WHERE ro.backend_id = ? AND ro.object_key = c.object_key
		)
	`, backendID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

// ListVersionsForObjectKey returns active versions referencing a given pack/chunk object key.
func (s *Store) ListVersionsForObjectKey(ctx context.Context, objectKey string) ([]PendingVersion, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT v.id, v.node_id, n.path, n.name, v.size, v.sha256, v.local_rel_path, v.storage_mode
		FROM data_chunks c
		JOIN file_versions v ON v.id = c.version_id
		JOIN nodes n ON n.id = v.node_id
		WHERE c.object_key = ?
	`, objectKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PendingVersion
	for rows.Next() {
		var pv PendingVersion
		if err := rows.Scan(&pv.VersionID, &pv.NodeID, &pv.NodePath, &pv.NodeName, &pv.Size, &pv.SHA256, &pv.LocalRelPath, &pv.StorageMode); err != nil {
			return nil, err
		}
		out = append(out, pv)
	}
	return out, rows.Err()
}

// GetVersionReplicas returns per-backend sync status for a given file version,
// honoring routing rules while also surfacing any backend that already holds objects for it.
func (s *Store) GetVersionReplicas(ctx context.Context, versionID string) ([]ReplicaStatus, error) {
	backends, err := s.ListBackends(ctx, true)
	if err != nil {
		return nil, err
	}
	if len(backends) == 0 {
		return nil, nil
	}

	var nodePath string
	var verSize int64
	if err := s.db.QueryRowContext(ctx, `
		SELECT n.path, v.size
		FROM file_versions v
		JOIN nodes n ON n.id = v.node_id
		WHERE v.id = ?
	`, versionID).Scan(&nodePath, &verSize); err != nil {
		return nil, err
	}

	targetSet := make(map[string]bool)
	if targets, err := s.ResolveTargetBackends(ctx, nodePath, verSize, backends); err == nil {
		for _, tb := range targets {
			targetSet[tb.ID] = true
		}
	}

	var totalObjects int
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT object_key) FROM data_chunks WHERE version_id = ?
	`, versionID).Scan(&totalObjects); err != nil {
		return nil, err
	}

	var out []ReplicaStatus
	for _, b := range backends {
		state := SyncPending
		hasRecord := false
		if b.Layout == LayoutMirror {
			var sVal string
			err := s.db.QueryRowContext(ctx, `
				SELECT sync_state FROM remote_objects
				WHERE backend_id = ? AND object_key = ?
			`, b.ID, "mirror:"+versionID).Scan(&sVal)
			if err == nil {
				state = sVal
				hasRecord = true
			}
		} else if totalObjects > 0 {
			var rowCount, syncedCount, failedCount int
			if err := s.db.QueryRowContext(ctx, `
				SELECT
					COUNT(ro.id),
					COALESCE(SUM(CASE WHEN ro.sync_state = ? THEN 1 ELSE 0 END), 0),
					COALESCE(SUM(CASE WHEN ro.sync_state = ? THEN 1 ELSE 0 END), 0)
				FROM (SELECT DISTINCT object_key FROM data_chunks WHERE version_id = ?) dc
				LEFT JOIN remote_objects ro ON ro.object_key = dc.object_key AND ro.backend_id = ?
			`, SyncSynced, SyncFailed, versionID, b.ID).Scan(&rowCount, &syncedCount, &failedCount); err != nil {
				return nil, err
			}
			hasRecord = rowCount > 0
			if syncedCount == totalObjects {
				state = SyncSynced
			} else if failedCount > 0 {
				state = SyncFailed
			}
		}
		if !targetSet[b.ID] && !hasRecord {
			continue
		}
		out = append(out, ReplicaStatus{
			BackendID:   b.ID,
			BackendName: b.Name,
			DriverType:  b.DriverType,
			Layout:      b.Layout,
			SyncState:   state,
		})
	}
	return out, nil
}

// CountSyncedReplicas returns how many enabled backends have ALL objects of versionID in SYNCED state.
func (s *Store) CountSyncedReplicas(ctx context.Context, versionID string) (int, error) {
	replicas, err := s.GetVersionReplicas(ctx, versionID)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, r := range replicas {
		if r.SyncState == SyncSynced {
			count++
		}
	}
	return count, nil
}
