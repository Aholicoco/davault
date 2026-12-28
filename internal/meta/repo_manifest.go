package meta

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// ManifestBackendMeta contains non-secret backend metadata exported inside a DVM1 manifest snapshot.
type ManifestBackendMeta struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	DriverType string `json:"driver_type"`
	Layout     string `json:"layout"`
	Priority   int    `json:"priority"`
	Enabled    bool   `json:"enabled"`
}

// ManifestData holds the full reconstructable metadata index of a DaVault instance.
type ManifestData struct {
	SchemaVersion int                   `json:"schema_version"`
	CreatedAt     time.Time             `json:"created_at"`
	Nodes         []Node                `json:"nodes"`
	FileVersions  []FileVersion         `json:"file_versions"`
	DataChunks    []DataChunk           `json:"data_chunks"`
	Backends      []ManifestBackendMeta `json:"backends"`
	RemoteObjects []RemoteObject        `json:"remote_objects"`
	RoutingRules  []RoutingRule         `json:"routing_rules"`
}

type ManifestImportStats struct {
	NodesImported    int `json:"nodes_imported"`
	VersionsImported int `json:"versions_imported"`
	ChunksImported   int `json:"chunks_imported"`
	ObjectsImported  int `json:"objects_imported"`
	RulesImported    int `json:"rules_imported"`
}

// ExportManifestData snapshots all metadata tables needed for bare-metal recovery in a single transaction.
func (s *Store) ExportManifestData(ctx context.Context) (*ManifestData, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	md := &ManifestData{
		SchemaVersion: 1,
		CreatedAt:     time.Now().UTC(),
	}

	// Nodes
	rows, err := tx.QueryContext(ctx, `
		SELECT id, COALESCE(parent_id, ''), name, path, is_dir, COALESCE(current_version_id, ''),
		       pinned, deleted_at, mtime, atime, created_at
		FROM nodes ORDER BY is_dir DESC, path ASC
	`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var n Node
		var isDir, pinned int
		var deletedAt sql.NullTime
		if err := rows.Scan(&n.ID, &n.ParentID, &n.Name, &n.Path, &isDir, &n.CurrentVersionID,
			&pinned, &deletedAt, &n.Mtime, &n.Atime, &n.CreatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		n.IsDir = isDir == 1
		n.Pinned = pinned == 1
		if deletedAt.Valid {
			t := deletedAt.Time
			n.DeletedAt = &t
		}
		md.Nodes = append(md.Nodes, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// FileVersions
	rows, err = tx.QueryContext(ctx, `
		SELECT id, node_id, version_no, size, sha256, local_state, local_rel_path, storage_mode, created_at
		FROM file_versions ORDER BY created_at ASC
	`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var v FileVersion
		if err := rows.Scan(&v.ID, &v.NodeID, &v.VersionNo, &v.Size, &v.SHA256, &v.LocalState, &v.LocalRelPath, &v.StorageMode, &v.CreatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		md.FileVersions = append(md.FileVersions, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// DataChunks
	rows, err = tx.QueryContext(ctx, `
		SELECT id, version_id, chunk_index, object_key, offset, raw_size, cipher_size, compression, nonce, chunk_sha256
		FROM data_chunks ORDER BY version_id ASC, chunk_index ASC
	`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var ch DataChunk
		if err := rows.Scan(&ch.ID, &ch.VersionID, &ch.ChunkIndex, &ch.ObjectKey, &ch.Offset, &ch.RawSize, &ch.CipherSize, &ch.Compression, &ch.Nonce, &ch.ChunkSHA256); err != nil {
			rows.Close()
			return nil, err
		}
		md.DataChunks = append(md.DataChunks, ch)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// RemoteBackends (metadata only, NO secrets)
	rows, err = tx.QueryContext(ctx, `
		SELECT id, name, driver_type, layout, priority, enabled FROM remote_backends ORDER BY priority ASC
	`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var bm ManifestBackendMeta
		var enabled int
		if err := rows.Scan(&bm.ID, &bm.Name, &bm.DriverType, &bm.Layout, &bm.Priority, &enabled); err != nil {
			rows.Close()
			return nil, err
		}
		bm.Enabled = enabled == 1
		md.Backends = append(md.Backends, bm)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// RemoteObjects
	rows, err = tx.QueryContext(ctx, `
		SELECT id, backend_id, object_key, object_type, remote_ref, size, sha256, sync_state, verified_at, created_at
		FROM remote_objects ORDER BY created_at ASC
	`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var ro RemoteObject
		var verifiedAt sql.NullTime
		if err := rows.Scan(&ro.ID, &ro.BackendID, &ro.ObjectKey, &ro.ObjectType, &ro.RemoteRef, &ro.Size, &ro.SHA256, &ro.SyncState, &verifiedAt, &ro.CreatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		if verifiedAt.Valid {
			t := verifiedAt.Time
			ro.VerifiedAt = &t
		}
		md.RemoteObjects = append(md.RemoteObjects, ro)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// RoutingRules
	rows, err = tx.QueryContext(ctx, `
		SELECT id, name, path_pattern, min_size, max_size, backend_ids, priority, stop_on_match, enabled, created_at
		FROM routing_rules ORDER BY priority ASC
	`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r RoutingRule
		var bJSON string
		var stop, enabled int
		if err := rows.Scan(&r.ID, &r.Name, &r.PathPattern, &r.MinSize, &r.MaxSize, &bJSON, &r.Priority, &stop, &enabled, &r.CreatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		_ = json.Unmarshal([]byte(bJSON), &r.BackendIDs)
		r.StopOnMatch = stop == 1
		r.Enabled = enabled == 1
		md.RoutingRules = append(md.RoutingRules, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return md, nil
}

// ImportManifestData restores metadata from a decrypted ManifestData snapshot into SQLite atomically.
// Versions are marked COLD unless a matching physical file exists under localDir with the expected size.
// Remote objects matching matchedManifestBackendID are remapped to recoveryBackend.ID.
func (s *Store) ImportManifestData(ctx context.Context, data *ManifestData, recoveryBackend *RemoteBackend, matchedManifestBackendID string, localDir string) (*ManifestImportStats, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	stats := &ManifestImportStats{}

	// Ensure recovery backend exists inside DB (preserving encrypted_config already encrypted under adopted cipher).
	knownBackends := make(map[string]bool)
	rows, err := tx.QueryContext(ctx, `SELECT id FROM remote_backends`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		knownBackends[id] = true
	}
	rows.Close()

	if recoveryBackend != nil {
		enabled := 0
		if recoveryBackend.Enabled {
			enabled = 1
		}
		created := recoveryBackend.CreatedAt
		if created.IsZero() {
			created = time.Now().UTC()
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO remote_backends (id, name, driver_type, layout, priority, encrypted_config, enabled, status, last_error, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, '', ?)
			ON CONFLICT(id) DO UPDATE SET
				encrypted_config = excluded.encrypted_config,
				enabled = excluded.enabled,
				status = excluded.status
		`, recoveryBackend.ID, recoveryBackend.Name, recoveryBackend.DriverType, recoveryBackend.Layout,
			recoveryBackend.Priority, recoveryBackend.EncryptedConfig, enabled, BackendStatusHealthy, created); err != nil {
			return nil, err
		}
		knownBackends[recoveryBackend.ID] = true
	}

	// Import nodes (upsert by id).
	for _, n := range data.Nodes {
		var parent any
		if n.ParentID != "" {
			parent = n.ParentID
		}
		isDir := 0
		if n.IsDir {
			isDir = 1
		}
		pinned := 0
		if n.Pinned {
			pinned = 1
		}
		var delAt any
		if n.DeletedAt != nil {
			delAt = *n.DeletedAt
		}
		var curVer any
		if n.CurrentVersionID != "" {
			curVer = n.CurrentVersionID
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO nodes (id, parent_id, name, path, is_dir, current_version_id, pinned, deleted_at, mtime, atime, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				parent_id = excluded.parent_id,
				name = excluded.name,
				path = excluded.path,
				is_dir = excluded.is_dir,
				current_version_id = excluded.current_version_id,
				pinned = excluded.pinned,
				deleted_at = excluded.deleted_at,
				mtime = excluded.mtime,
				atime = excluded.atime
		`, n.ID, parent, n.Name, n.Path, isDir, curVer, pinned, delAt, n.Mtime, n.Atime, n.CreatedAt); err != nil {
			return nil, err
		}
		stats.NodesImported++
	}

	// Import file versions (mark COLD unless local file already exists with matching size).
	for _, v := range data.FileVersions {
		localState := LocalStateCold
		if localDir != "" && v.LocalRelPath != "" {
			fp := filepath.Join(localDir, filepath.FromSlash(v.LocalRelPath))
			if fi, statErr := os.Stat(fp); statErr == nil && !fi.IsDir() && fi.Size() == v.Size {
				localState = LocalStateHot
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO file_versions (id, node_id, version_no, size, sha256, local_state, local_rel_path, storage_mode, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				size = excluded.size,
				sha256 = excluded.sha256,
				local_state = excluded.local_state,
				local_rel_path = excluded.local_rel_path,
				storage_mode = excluded.storage_mode
		`, v.ID, v.NodeID, v.VersionNo, v.Size, v.SHA256, localState, v.LocalRelPath, v.StorageMode, v.CreatedAt); err != nil {
			return nil, err
		}
		stats.VersionsImported++
	}

	// Import data chunks.
	for _, ch := range data.DataChunks {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO data_chunks (id, version_id, chunk_index, object_key, offset, raw_size, cipher_size, compression, nonce, chunk_sha256)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO NOTHING
		`, ch.ID, ch.VersionID, ch.ChunkIndex, ch.ObjectKey, ch.Offset, ch.RawSize, ch.CipherSize, ch.Compression, ch.Nonce, ch.ChunkSHA256); err != nil {
			return nil, err
		}
		stats.ChunksImported++
	}

	// Import remote objects belonging to the recovery backend (remapped) or already-configured backends.
	for _, ro := range data.RemoteObjects {
		targetBackendID := ro.BackendID
		if recoveryBackend != nil && matchedManifestBackendID != "" && ro.BackendID == matchedManifestBackendID {
			targetBackendID = recoveryBackend.ID
		}
		if !knownBackends[targetBackendID] {
			continue
		}
		var verifiedAt any
		if ro.VerifiedAt != nil {
			verifiedAt = *ro.VerifiedAt
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO remote_objects (id, backend_id, object_key, object_type, remote_ref, size, sha256, sync_state, verified_at, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(backend_id, object_key) DO UPDATE SET
				remote_ref = excluded.remote_ref,
				size = excluded.size,
				sha256 = excluded.sha256,
				sync_state = excluded.sync_state,
				verified_at = excluded.verified_at
		`, ro.ID, targetBackendID, ro.ObjectKey, ro.ObjectType, ro.RemoteRef, ro.Size, ro.SHA256, ro.SyncState, verifiedAt, ro.CreatedAt); err != nil {
			return nil, err
		}
		stats.ObjectsImported++
	}

	// Import routing rules, remapping matchedManifestBackendID -> recoveryBackend.ID.
	for _, r := range data.RoutingRules {
		remappedIDs := make([]string, 0, len(r.BackendIDs))
		for _, bid := range r.BackendIDs {
			if recoveryBackend != nil && matchedManifestBackendID != "" && bid == matchedManifestBackendID {
				remappedIDs = append(remappedIDs, recoveryBackend.ID)
			} else {
				remappedIDs = append(remappedIDs, bid)
			}
		}
		bJSON, _ := json.Marshal(remappedIDs)
		stop := 0
		if r.StopOnMatch {
			stop = 1
		}
		enabled := 0
		if r.Enabled {
			enabled = 1
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO routing_rules (id, name, path_pattern, min_size, max_size, backend_ids, priority, stop_on_match, enabled, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				name = excluded.name,
				path_pattern = excluded.path_pattern,
				min_size = excluded.min_size,
				max_size = excluded.max_size,
				backend_ids = excluded.backend_ids,
				priority = excluded.priority,
				stop_on_match = excluded.stop_on_match,
				enabled = excluded.enabled
		`, r.ID, r.Name, r.PathPattern, r.MinSize, r.MaxSize, string(bJSON), r.Priority, stop, enabled, r.CreatedAt); err != nil {
			return nil, err
		}
		stats.RulesImported++
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return stats, nil
}
