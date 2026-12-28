package meta

import (
	"context"
	"database/sql"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

func (s *Store) EnsureAdminUser(ctx context.Context, username, password string) error {
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE username = ?`, username).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO users (id, username, password_hash, role, webdav_root, can_write, quota_bytes, created_at)
		VALUES (?, ?, ?, 'admin', '/', 1, 0, ?)
	`, uuid.NewString(), username, string(hash), time.Now().UTC())
	return err
}

func (s *Store) GetUserByUsername(ctx context.Context, username string) (*User, error) {
	var u User
	var canWrite int
	err := s.db.QueryRowContext(ctx, `
		SELECT id, username, password_hash, role, webdav_root, can_write, quota_bytes, created_at
		FROM users WHERE username = ?
	`, username).Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.WebDAVRoot, &canWrite, &u.QuotaBytes, &u.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	u.CanWrite = canWrite == 1
	return &u, nil
}

func (s *Store) AuthenticateUser(ctx context.Context, username, password string) (*User, error) {
	u, err := s.GetUserByUsername(ctx, username)
	if err != nil {
		return nil, err
	}
	if err := bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(password)); err != nil {
		return nil, ErrNotFound
	}
	return u, nil
}

func (s *Store) AppendAuditLog(ctx context.Context, actor, action, targetPath, detail string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO audit_logs (actor, action, target_path, detail, created_at)
		VALUES (?, ?, ?, ?, ?)
	`, actor, action, targetPath, detail, time.Now().UTC())
	return err
}

func (s *Store) ListAuditLogs(ctx context.Context, limit int) ([]AuditLog, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, actor, action, target_path, detail, created_at
		FROM audit_logs ORDER BY id DESC LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditLog
	for rows.Next() {
		var a AuditLog
		if err := rows.Scan(&a.ID, &a.Actor, &a.Action, &a.TargetPath, &a.Detail, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) GetDashboardStats(ctx context.Context) (*DashboardStats, error) {
	var st DashboardStats
	if err := s.db.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN is_dir = 0 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN is_dir = 1 AND id != 'root' THEN 1 ELSE 0 END), 0)
		FROM nodes WHERE deleted_at IS NULL
	`).Scan(&st.TotalFiles, &st.TotalDirs); err != nil {
		return nil, err
	}

	if err := s.db.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN v.local_state = 'HOT' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN v.local_state = 'COLD' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(v.size), 0),
			COALESCE(SUM(CASE WHEN v.local_state = 'HOT' THEN v.size ELSE 0 END), 0)
		FROM nodes n
		JOIN file_versions v ON v.id = n.current_version_id
		WHERE n.is_dir = 0 AND n.deleted_at IS NULL
	`).Scan(&st.HotFiles, &st.ColdFiles, &st.TotalBytes, &st.LocalHotBytes); err != nil {
		return nil, err
	}

	if err := s.db.QueryRowContext(ctx, `
		SELECT
			COUNT(*),
			COALESCE(SUM(CASE WHEN status = 'HEALTHY' AND enabled = 1 THEN 1 ELSE 0 END), 0)
		FROM remote_backends
	`).Scan(&st.BackendsTotal, &st.BackendsOnline); err != nil {
		return nil, err
	}

	if err := s.db.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN state = 'PENDING' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN state = 'RUNNING' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN state = 'FAILED' THEN 1 ELSE 0 END), 0)
		FROM jobs
	`).Scan(&st.JobsPending, &st.JobsRunning, &st.JobsFailed); err != nil {
		return nil, err
	}

	return &st, nil
}
