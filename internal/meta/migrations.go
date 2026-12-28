package meta

import (
	"context"
	"time"
)

const schemaSQL = `
CREATE TABLE IF NOT EXISTS system_meta (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS users (
	id TEXT PRIMARY KEY,
	username TEXT UNIQUE NOT NULL,
	password_hash TEXT NOT NULL,
	role TEXT NOT NULL,
	webdav_root TEXT NOT NULL DEFAULT '/',
	can_write INTEGER NOT NULL DEFAULT 1,
	quota_bytes INTEGER NOT NULL DEFAULT 0,
	created_at DATETIME NOT NULL
);

CREATE TABLE IF NOT EXISTS nodes (
	id TEXT PRIMARY KEY,
	parent_id TEXT,
	name TEXT NOT NULL,
	path TEXT UNIQUE NOT NULL,
	is_dir INTEGER NOT NULL,
	current_version_id TEXT,
	pinned INTEGER NOT NULL DEFAULT 0,
	deleted_at DATETIME,
	mtime DATETIME NOT NULL,
	atime DATETIME NOT NULL,
	created_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_nodes_parent_deleted ON nodes(parent_id, deleted_at);
CREATE INDEX IF NOT EXISTS idx_nodes_path ON nodes(path);

CREATE TABLE IF NOT EXISTS file_versions (
	id TEXT PRIMARY KEY,
	node_id TEXT NOT NULL REFERENCES nodes(id),
	version_no INTEGER NOT NULL,
	size INTEGER NOT NULL,
	sha256 TEXT NOT NULL,
	local_state TEXT NOT NULL,
	local_rel_path TEXT NOT NULL,
	storage_mode TEXT NOT NULL,
	created_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_file_versions_node_ver ON file_versions(node_id, version_no);

CREATE TABLE IF NOT EXISTS data_chunks (
	id TEXT PRIMARY KEY,
	version_id TEXT NOT NULL REFERENCES file_versions(id),
	chunk_index INTEGER NOT NULL,
	object_key TEXT NOT NULL,
	offset INTEGER NOT NULL,
	raw_size INTEGER NOT NULL,
	cipher_size INTEGER NOT NULL,
	compression TEXT NOT NULL,
	nonce BLOB NOT NULL,
	chunk_sha256 TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_data_chunks_version_idx ON data_chunks(version_id, chunk_index);
CREATE INDEX IF NOT EXISTS idx_data_chunks_object_key ON data_chunks(object_key);

CREATE TABLE IF NOT EXISTS remote_backends (
	id TEXT PRIMARY KEY,
	name TEXT UNIQUE NOT NULL,
	driver_type TEXT NOT NULL,
	layout TEXT NOT NULL,
	priority INTEGER NOT NULL DEFAULT 100,
	encrypted_config TEXT NOT NULL,
	enabled INTEGER NOT NULL DEFAULT 1,
	status TEXT NOT NULL DEFAULT 'UNKNOWN',
	last_check_at DATETIME,
	last_error TEXT NOT NULL DEFAULT '',
	created_at DATETIME NOT NULL
);

CREATE TABLE IF NOT EXISTS remote_objects (
	id TEXT PRIMARY KEY,
	backend_id TEXT NOT NULL REFERENCES remote_backends(id) ON DELETE CASCADE,
	object_key TEXT NOT NULL,
	object_type TEXT NOT NULL,
	remote_ref TEXT NOT NULL DEFAULT '',
	size INTEGER NOT NULL,
	sha256 TEXT NOT NULL DEFAULT '',
	sync_state TEXT NOT NULL,
	verified_at DATETIME,
	created_at DATETIME NOT NULL,
	UNIQUE(backend_id, object_key)
);
CREATE INDEX IF NOT EXISTS idx_remote_objects_key_state ON remote_objects(object_key, sync_state);

CREATE TABLE IF NOT EXISTS jobs (
	id TEXT PRIMARY KEY,
	job_type TEXT NOT NULL,
	dedupe_key TEXT NOT NULL DEFAULT '',
	payload TEXT NOT NULL,
	state TEXT NOT NULL,
	retries INTEGER NOT NULL DEFAULT 0,
	max_retries INTEGER NOT NULL DEFAULT 5,
	next_run_at DATETIME NOT NULL,
	last_error TEXT NOT NULL DEFAULT '',
	created_at DATETIME NOT NULL,
	updated_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_jobs_state_next ON jobs(state, next_run_at);

CREATE TABLE IF NOT EXISTS audit_logs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	actor TEXT NOT NULL,
	action TEXT NOT NULL,
	target_path TEXT NOT NULL DEFAULT '',
	detail TEXT NOT NULL DEFAULT '',
	created_at DATETIME NOT NULL
);

CREATE TABLE IF NOT EXISTS routing_rules (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	path_pattern TEXT NOT NULL,
	min_size INTEGER NOT NULL DEFAULT 0,
	max_size INTEGER NOT NULL DEFAULT 0,
	backend_ids TEXT NOT NULL,
	priority INTEGER NOT NULL DEFAULT 100,
	stop_on_match INTEGER NOT NULL DEFAULT 1,
	enabled INTEGER NOT NULL DEFAULT 1,
	created_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_routing_rules_enabled_prio ON routing_rules(enabled, priority);
`

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, schemaSQL); err != nil {
		return err
	}
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO nodes (id, parent_id, name, path, is_dir, pinned, mtime, atime, created_at)
		VALUES ('root', NULL, '', '/', 1, 1, ?, ?, ?)
	`, now, now, now)
	return err
}
