package meta

import (
	"context"
	"database/sql"
	"time"

	"github.com/google/uuid"
)

func (s *Store) CreateBackend(ctx context.Context, b *RemoteBackend) error {
	if b.ID == "" {
		b.ID = uuid.NewString()
	}
	if b.Layout == "" {
		b.Layout = LayoutPackEnc
	}
	if b.Priority == 0 {
		b.Priority = 100
	}
	if b.Status == "" {
		b.Status = BackendStatusUnknown
	}
	b.CreatedAt = time.Now().UTC()
	enabled := 0
	if b.Enabled {
		enabled = 1
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO remote_backends (id, name, driver_type, layout, priority, encrypted_config, enabled, status, last_error, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, b.ID, b.Name, b.DriverType, b.Layout, b.Priority, b.EncryptedConfig, enabled, b.Status, b.LastError, b.CreatedAt)
	return err
}

func (s *Store) UpdateBackend(ctx context.Context, b *RemoteBackend) error {
	enabled := 0
	if b.Enabled {
		enabled = 1
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE remote_backends
		SET name = ?, layout = ?, priority = ?, encrypted_config = ?, enabled = ?
		WHERE id = ?
	`, b.Name, b.Layout, b.Priority, b.EncryptedConfig, enabled, b.ID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteBackend(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM remote_backends WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) GetBackendByID(ctx context.Context, id string) (*RemoteBackend, error) {
	var b RemoteBackend
	var enabled int
	var lastCheck sql.NullTime
	err := s.db.QueryRowContext(ctx, `
		SELECT id, name, driver_type, layout, priority, encrypted_config, enabled, status, last_check_at, last_error, created_at
		FROM remote_backends WHERE id = ?
	`, id).Scan(&b.ID, &b.Name, &b.DriverType, &b.Layout, &b.Priority, &b.EncryptedConfig, &enabled, &b.Status, &lastCheck, &b.LastError, &b.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	b.Enabled = enabled == 1
	if lastCheck.Valid {
		t := lastCheck.Time
		b.LastCheckAt = &t
	}
	return &b, nil
}

func (s *Store) ListBackends(ctx context.Context, enabledOnly bool) ([]RemoteBackend, error) {
	q := `
		SELECT id, name, driver_type, layout, priority, encrypted_config, enabled, status, last_check_at, last_error, created_at
		FROM remote_backends
	`
	if enabledOnly {
		q += ` WHERE enabled = 1`
	}
	q += ` ORDER BY priority ASC, name ASC`

	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []RemoteBackend
	for rows.Next() {
		var b RemoteBackend
		var enabled int
		var lastCheck sql.NullTime
		if err := rows.Scan(&b.ID, &b.Name, &b.DriverType, &b.Layout, &b.Priority, &b.EncryptedConfig, &enabled, &b.Status, &lastCheck, &b.LastError, &b.CreatedAt); err != nil {
			return nil, err
		}
		b.Enabled = enabled == 1
		if lastCheck.Valid {
			t := lastCheck.Time
			b.LastCheckAt = &t
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *Store) UpdateBackendStatus(ctx context.Context, id, status, lastErr string) error {
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		UPDATE remote_backends SET status = ?, last_check_at = ?, last_error = ? WHERE id = ?
	`, status, now, lastErr, id)
	return err
}

func (s *Store) UpsertRemoteObject(ctx context.Context, ro *RemoteObject) error {
	if ro.ID == "" {
		ro.ID = uuid.NewString()
	}
	if ro.CreatedAt.IsZero() {
		ro.CreatedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO remote_objects (id, backend_id, object_key, object_type, remote_ref, size, sha256, sync_state, verified_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(backend_id, object_key) DO UPDATE SET
			remote_ref = excluded.remote_ref,
			size = excluded.size,
			sha256 = CASE WHEN excluded.sha256 != '' THEN excluded.sha256 ELSE remote_objects.sha256 END,
			sync_state = excluded.sync_state,
			verified_at = excluded.verified_at
	`, ro.ID, ro.BackendID, ro.ObjectKey, ro.ObjectType, ro.RemoteRef, ro.Size, ro.SHA256, ro.SyncState, ro.VerifiedAt, ro.CreatedAt)
	return err
}

func (s *Store) GetRemoteObject(ctx context.Context, backendID, objectKey string) (*RemoteObject, error) {
	var ro RemoteObject
	var verifiedAt sql.NullTime
	err := s.db.QueryRowContext(ctx, `
		SELECT id, backend_id, object_key, object_type, remote_ref, size, sha256, sync_state, verified_at, created_at
		FROM remote_objects WHERE backend_id = ? AND object_key = ?
	`, backendID, objectKey).Scan(&ro.ID, &ro.BackendID, &ro.ObjectKey, &ro.ObjectType, &ro.RemoteRef, &ro.Size, &ro.SHA256, &ro.SyncState, &verifiedAt, &ro.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if verifiedAt.Valid {
		t := verifiedAt.Time
		ro.VerifiedAt = &t
	}
	return &ro, nil
}

// GetSyncedRemoteObjectsByKey returns synced replicas ordered by backend priority ASC for failover recall.
func (s *Store) GetSyncedRemoteObjectsByKey(ctx context.Context, objectKey string) ([]SyncedCandidate, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT ro.id, ro.backend_id, ro.object_key, ro.object_type, ro.remote_ref, ro.size, ro.sha256, ro.sync_state, ro.verified_at, ro.created_at,
		       b.driver_type, b.layout, b.priority, b.name, b.encrypted_config
		FROM remote_objects ro
		JOIN remote_backends b ON b.id = ro.backend_id
		WHERE ro.object_key = ? AND ro.sync_state = ? AND b.enabled = 1
		ORDER BY b.priority ASC, b.name ASC
	`, objectKey, SyncSynced)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []SyncedCandidate
	for rows.Next() {
		var c SyncedCandidate
		var verifiedAt sql.NullTime
		if err := rows.Scan(
			&c.ID, &c.BackendID, &c.ObjectKey, &c.ObjectType, &c.RemoteRef, &c.Size, &c.SHA256, &c.SyncState, &verifiedAt, &c.CreatedAt,
			&c.DriverType, &c.Layout, &c.Priority, &c.BackendName, &c.EncryptedConfig,
		); err != nil {
			return nil, err
		}
		if verifiedAt.Valid {
			t := verifiedAt.Time
			c.VerifiedAt = &t
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// AreAllBackendsSyncedForObject returns true if no PENDING or FAILED remote_objects rows remain for objectKey.
func (s *Store) AreAllBackendsSyncedForObject(ctx context.Context, objectKey string) (bool, error) {
	var total, synced int
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(CASE WHEN sync_state = ? THEN 1 ELSE 0 END), 0)
		FROM remote_objects WHERE object_key = ?
	`, SyncSynced, objectKey).Scan(&total, &synced); err != nil {
		return false, err
	}
	return total > 0 && synced == total, nil
}
