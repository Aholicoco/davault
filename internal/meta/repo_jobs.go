package meta

import (
	"context"
	"database/sql"
	"math"
	"time"

	"github.com/google/uuid"
)

// EnqueueJob inserts a job unless an active (PENDING/RUNNING) job with the same dedupeKey exists.
func (s *Store) EnqueueJob(ctx context.Context, jobType, dedupeKey, payload string, maxRetries int) (*Job, bool, error) {
	if maxRetries <= 0 {
		maxRetries = 5
	}
	now := time.Now().UTC()

	if dedupeKey != "" {
		var existingID string
		err := s.db.QueryRowContext(ctx, `
			SELECT id FROM jobs WHERE dedupe_key = ? AND state IN (?, ?) LIMIT 1
		`, dedupeKey, JobPending, JobRunning).Scan(&existingID)
		if err == nil {
			return nil, false, nil
		}
		if err != sql.ErrNoRows {
			return nil, false, err
		}
	}

	j := &Job{
		ID:         uuid.NewString(),
		JobType:    jobType,
		DedupeKey:  dedupeKey,
		Payload:    payload,
		State:      JobPending,
		Retries:    0,
		MaxRetries: maxRetries,
		NextRunAt:  now,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO jobs (id, job_type, dedupe_key, payload, state, retries, max_retries, next_run_at, last_error, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?)
	`, j.ID, j.JobType, j.DedupeKey, j.Payload, j.State, j.Retries, j.MaxRetries, j.NextRunAt, j.CreatedAt, j.UpdatedAt)
	if err != nil {
		return nil, false, err
	}
	return j, true, nil
}

// ClaimNextJob atomically selects the next due PENDING job and marks it RUNNING.
func (s *Store) ClaimNextJob(ctx context.Context) (*Job, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	now := time.Now().UTC()
	var j Job
	err = tx.QueryRowContext(ctx, `
		SELECT id, job_type, dedupe_key, payload, state, retries, max_retries, next_run_at, last_error, created_at, updated_at
		FROM jobs
		WHERE state = ? AND next_run_at <= ?
		ORDER BY next_run_at ASC, created_at ASC
		LIMIT 1
	`, JobPending, now).Scan(
		&j.ID, &j.JobType, &j.DedupeKey, &j.Payload, &j.State, &j.Retries, &j.MaxRetries,
		&j.NextRunAt, &j.LastError, &j.CreatedAt, &j.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	j.State = JobRunning
	j.UpdatedAt = now
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET state = ?, updated_at = ? WHERE id = ?`, j.State, now, j.ID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &j, nil
}

func (s *Store) CompleteJob(ctx context.Context, id string) error {
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `UPDATE jobs SET state = ?, last_error = '', updated_at = ? WHERE id = ?`, JobDone, now, id)
	return err
}

// FailJob increments retries and either schedules exponential backoff or marks the job FAILED.
func (s *Store) FailJob(ctx context.Context, id, lastErr string) (terminal bool, err error) {
	var retries, maxRetries int
	if err := s.db.QueryRowContext(ctx, `SELECT retries, max_retries FROM jobs WHERE id = ?`, id).Scan(&retries, &maxRetries); err != nil {
		return false, err
	}
	retries++
	now := time.Now().UTC()
	if retries >= maxRetries {
		_, err = s.db.ExecContext(ctx, `
			UPDATE jobs SET state = ?, retries = ?, last_error = ?, updated_at = ? WHERE id = ?
		`, JobFailed, retries, lastErr, now, id)
		return true, err
	}
	backoffSec := math.Min(300, math.Pow(2, float64(retries)))
	nextRun := now.Add(time.Duration(backoffSec) * time.Second)
	_, err = s.db.ExecContext(ctx, `
		UPDATE jobs SET state = ?, retries = ?, next_run_at = ?, last_error = ?, updated_at = ? WHERE id = ?
	`, JobPending, retries, nextRun, lastErr, now, id)
	return false, err
}

func (s *Store) RetryJob(ctx context.Context, id string) error {
	now := time.Now().UTC()
	res, err := s.db.ExecContext(ctx, `
		UPDATE jobs SET state = ?, retries = 0, next_run_at = ?, last_error = '', updated_at = ?
		WHERE id = ?
	`, JobPending, now, now, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ResetStaleRunningJobs resets jobs left in RUNNING state from an abrupt shutdown back to PENDING.
func (s *Store) ResetStaleRunningJobs(ctx context.Context) error {
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		UPDATE jobs SET state = ?, next_run_at = ?, updated_at = ? WHERE state = ?
	`, JobPending, now, now, JobRunning)
	return err
}

func (s *Store) ListJobs(ctx context.Context, state string, limit int) ([]Job, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var rows *sql.Rows
	var err error
	if state != "" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, job_type, dedupe_key, payload, state, retries, max_retries, next_run_at, last_error, created_at, updated_at
			FROM jobs WHERE state = ? ORDER BY updated_at DESC LIMIT ?
		`, state, limit)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, job_type, dedupe_key, payload, state, retries, max_retries, next_run_at, last_error, created_at, updated_at
			FROM jobs ORDER BY updated_at DESC LIMIT ?
		`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Job
	for rows.Next() {
		var j Job
		if err := rows.Scan(
			&j.ID, &j.JobType, &j.DedupeKey, &j.Payload, &j.State, &j.Retries, &j.MaxRetries,
			&j.NextRunAt, &j.LastError, &j.CreatedAt, &j.UpdatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}
