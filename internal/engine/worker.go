package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/davault/davault/internal/config"
	"github.com/davault/davault/internal/crypto"
	"github.com/davault/davault/internal/meta"
	"github.com/davault/davault/internal/notify"
	"github.com/davault/davault/internal/storage"
)

// Engine coordinates debounced writes, hybrid packing/chunking, background job workers, recall, and local scanning.
type Engine struct {
	cfg      *config.Config
	store    *meta.Store
	cipher   *crypto.Cipher
	backends *BackendManager
	Recall   *RecallManager
	Metrics  *Metrics
	notifier *notify.Notifier
	log      *slog.Logger

	mu            sync.Mutex
	dirty         map[string]time.Time
	manifestDirty bool
	wakeCh        chan struct{}
	cancel        context.CancelFunc
	wg            sync.WaitGroup
	flushRunning  sync.Mutex
}

func New(cfg *config.Config, store *meta.Store, cipher *crypto.Cipher, registry *storage.Registry, logger *slog.Logger) *Engine {
	if logger == nil {
		logger = slog.Default()
	}
	bm := NewBackendManager(store, cipher, registry)
	rm := NewRecallManager(store, cipher, bm, cfg.Storage.LocalDir, cfg.Storage.TempDir, cfg.Backup.MinEvictReplicas)
	nf := notify.NewNotifier(store, cipher)
	metrics := &Metrics{}
	rm.SetMetrics(metrics)
	return &Engine{
		cfg:      cfg,
		store:    store,
		cipher:   cipher,
		backends: bm,
		Recall:   rm,
		Metrics:  metrics,
		notifier: nf,
		log:      logger,
		dirty:    make(map[string]time.Time),
		wakeCh:   make(chan struct{}, 1),
	}
}

func (e *Engine) Backends() *BackendManager  { return e.backends }
func (e *Engine) Notifier() *notify.Notifier { return e.notifier }

// NotifyWrite records a modified path for debounced packing/backup.
func (e *Engine) NotifyWrite(canonicalPath string) {
	if e.cfg.Backup.ShouldIgnoreBackup(canonicalPath) {
		return
	}
	e.mu.Lock()
	e.dirty[canonicalPath] = time.Now()
	e.mu.Unlock()
	select {
	case e.wakeCh <- struct{}{}:
	default:
	}
}

// Start launches the debounce/periodic packer loop, persistent job worker loop, and M3 maintenance loop.
func (e *Engine) Start(ctx context.Context) error {
	if err := os.MkdirAll(e.cfg.Storage.LocalDir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(e.cfg.Storage.TempDir, "stage"), 0o755); err != nil {
		return err
	}
	if err := e.store.ResetStaleRunningJobs(ctx); err != nil {
		return err
	}
	if err := e.ScanLocalDir(ctx); err != nil {
		e.log.Warn("initial local directory scan failed", "err", err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	e.cancel = cancel

	e.wg.Add(3)
	go e.packLoop(runCtx)
	go e.workerLoop(runCtx)
	go e.maintenanceLoop(runCtx)
	return nil
}

func (e *Engine) Stop() {
	if e.cancel != nil {
		e.cancel()
	}
	e.wg.Wait()
	e.backends.Close()
}

func (e *Engine) maintenanceLoop(ctx context.Context) {
	defer e.wg.Done()
	evictInterval := e.cfg.Maintenance.EvictInterval.Duration
	if evictInterval <= 0 {
		evictInterval = 10 * time.Minute
	}
	gcInterval := e.cfg.Maintenance.GCInterval.Duration
	if gcInterval <= 0 {
		gcInterval = 6 * time.Hour
	}
	verifyInterval := e.cfg.Maintenance.VerifyInterval.Duration
	if verifyInterval <= 0 {
		verifyInterval = 24 * time.Hour
	}

	evictTicker := time.NewTicker(evictInterval)
	defer evictTicker.Stop()
	gcTicker := time.NewTicker(gcInterval)
	defer gcTicker.Stop()
	verifyTicker := time.NewTicker(verifyInterval)
	defer verifyTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-evictTicker.C:
			if _, err := e.RunAutoEvictNow(ctx, false); err != nil && !errors.Is(err, context.Canceled) {
				e.log.Warn("scheduled auto-evict failed", "err", err)
			}
		case <-gcTicker.C:
			if e.GetMaintenancePolicy(ctx).GCEnabled {
				if _, err := e.RunGCNow(ctx); err != nil && !errors.Is(err, context.Canceled) {
					e.log.Warn("scheduled gc failed", "err", err)
				}
			}
		case <-verifyTicker.C:
			pol := e.GetMaintenancePolicy(ctx)
			if pol.VerifyEnabled {
				if _, err := e.RunVerifyNow(ctx, pol.VerifyFullDecrypt); err != nil && !errors.Is(err, context.Canceled) {
					e.log.Warn("scheduled verify failed", "err", err)
				}
			}
		}
	}
}

func (e *Engine) packLoop(ctx context.Context) {
	defer e.wg.Done()
	flushTicker := time.NewTicker(e.cfg.Backup.PackFlushInterval.Duration)
	defer flushTicker.Stop()
	debounceTicker := time.NewTicker(1 * time.Second)
	defer debounceTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-flushTicker.C:
			if err := e.PackAndSchedule(ctx); err != nil && !errors.Is(err, context.Canceled) {
				e.log.Warn("periodic pack failed", "err", err)
			}
			e.signalWake()
			e.maybeBackupManifest(ctx)
		case <-debounceTicker.C:
			if e.hasSettledDirty() {
				if err := e.PackAndSchedule(ctx); err != nil && !errors.Is(err, context.Canceled) {
					e.log.Warn("debounced pack failed", "err", err)
				}
				e.signalWake()
			}
		}
	}
}

func (e *Engine) maybeBackupManifest(ctx context.Context) {
	e.mu.Lock()
	dirty := e.manifestDirty
	e.manifestDirty = false
	e.mu.Unlock()
	if !dirty {
		return
	}
	if _, err := e.BackupManifestNow(ctx); err != nil && !errors.Is(err, context.Canceled) {
		e.log.Warn("automatic manifest backup failed", "err", err)
	}
}

func (e *Engine) hasSettledDirty() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.dirty) == 0 {
		return false
	}
	delay := e.cfg.Backup.DebounceDelay.Duration
	now := time.Now()
	settled := false
	for p, ts := range e.dirty {
		if now.Sub(ts) >= delay {
			delete(e.dirty, p)
			settled = true
		}
	}
	return settled
}

func (e *Engine) signalWake() {
	select {
	case e.wakeCh <- struct{}{}:
	default:
	}
}

func (e *Engine) workerLoop(ctx context.Context) {
	defer e.wg.Done()
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		ran, err := e.runOneJob(ctx)
		if err != nil && !errors.Is(err, context.Canceled) {
			e.log.Warn("worker job error", "err", err)
		}
		if ran {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-e.wakeCh:
		case <-ticker.C:
		}
	}
}

// FlushNow immediately packs/chunks all pending HOT versions, drains all currently due jobs,
// and triggers an encrypted manifest snapshot backup when new backups succeeded.
func (e *Engine) FlushNow(ctx context.Context) (int, error) {
	e.flushRunning.Lock()
	defer e.flushRunning.Unlock()

	e.mu.Lock()
	clear(e.dirty)
	e.mu.Unlock()

	if err := e.PackAndSchedule(ctx); err != nil {
		return 0, err
	}
	processed := 0
	for {
		ran, err := e.runOneJob(ctx)
		if err != nil {
			e.log.Warn("flush job error", "err", err)
		}
		if !ran {
			break
		}
		processed++
	}
	if processed > 0 {
		e.mu.Lock()
		e.manifestDirty = false
		e.mu.Unlock()
		if _, err := e.BackupManifestNow(ctx); err != nil {
			e.log.Warn("post-flush manifest backup failed", "err", err)
		}
	}
	return processed, nil
}

func (e *Engine) runOneJob(ctx context.Context) (bool, error) {
	job, err := e.store.ClaimNextJob(ctx)
	if err != nil || job == nil {
		return false, err
	}

	var execErr error
	switch job.JobType {
	case meta.JobTypeUploadObject:
		execErr = e.execUploadObject(ctx, job.Payload)
	case meta.JobTypeUploadMirror:
		execErr = e.execUploadMirror(ctx, job.Payload)
	default:
		execErr = fmt.Errorf("unknown job type %q", job.JobType)
	}

	if execErr != nil {
		e.Metrics.JobsFailedTotal.Add(1)
		terminal, _ := e.store.FailJob(ctx, job.ID, execErr.Error())
		if terminal && e.notifier != nil {
			_ = e.notifier.Send(ctx, "备份任务最终失败", fmt.Sprintf("任务类型: %s\n去重键: %s\n错误: %s", job.JobType, job.DedupeKey, execErr.Error()))
		}
		return true, execErr
	}
	e.Metrics.JobsCompletedTotal.Add(1)
	_ = e.store.CompleteJob(ctx, job.ID)
	e.mu.Lock()
	e.manifestDirty = true
	e.mu.Unlock()
	return true, nil
}

func (e *Engine) execUploadObject(ctx context.Context, payloadStr string) error {
	var p uploadObjectPayload
	if err := json.Unmarshal([]byte(payloadStr), &p); err != nil {
		return err
	}
	stageFile := e.stagePath(p.ObjectKey)
	if _, err := os.Stat(stageFile); err != nil {
		if err := e.restageObjectFromPeer(ctx, p.ObjectKey, stageFile); err != nil {
			return fmt.Errorf("staged object missing %q: %w", p.ObjectKey, err)
		}
	}
	f, err := os.Open(stageFile)
	if err != nil {
		return err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return err
	}
	b, drv, err := e.backends.GetDriver(ctx, p.BackendID)
	if err != nil {
		_ = e.store.UpsertRemoteObject(ctx, &meta.RemoteObject{
			BackendID: p.BackendID, ObjectKey: p.ObjectKey, ObjectType: p.ObjectType,
			Size: fi.Size(), SHA256: p.SHA256, SyncState: meta.SyncFailed,
		})
		return err
	}
	res, err := drv.Put(ctx, p.ObjectKey, f, fi.Size())
	if err != nil {
		_ = e.store.UpdateBackendStatus(ctx, b.ID, meta.BackendStatusError, err.Error())
		_ = e.store.UpsertRemoteObject(ctx, &meta.RemoteObject{
			BackendID: p.BackendID, ObjectKey: p.ObjectKey, ObjectType: p.ObjectType,
			Size: fi.Size(), SHA256: p.SHA256, SyncState: meta.SyncFailed,
		})
		return err
	}

	now := time.Now().UTC()
	_ = e.store.UpdateBackendStatus(ctx, b.ID, meta.BackendStatusHealthy, "")
	if err := e.store.UpsertRemoteObject(ctx, &meta.RemoteObject{
		BackendID:  p.BackendID,
		ObjectKey:  p.ObjectKey,
		ObjectType: p.ObjectType,
		RemoteRef:  res.RemoteRef,
		Size:       res.Size,
		SHA256:     p.SHA256,
		SyncState:  meta.SyncSynced,
		VerifiedAt: &now,
	}); err != nil {
		return err
	}

	_ = e.store.AppendAuditLog(ctx, "worker", "BACKUP_OBJECT", p.ObjectKey, fmt.Sprintf("backend=%s size=%d", b.Name, res.Size))

	// Cleanup staged file once all tracked backends for this object are SYNCED.
	if allDone, err := e.store.AreAllBackendsSyncedForObject(ctx, p.ObjectKey); err == nil && allDone {
		_ = os.Remove(stageFile)
	}
	return nil
}

func (e *Engine) execUploadMirror(ctx context.Context, payloadStr string) error {
	var p uploadMirrorPayload
	if err := json.Unmarshal([]byte(payloadStr), &p); err != nil {
		return err
	}
	localFile := e.localPath(p.LocalRelPath)
	f, err := os.Open(localFile)
	if err != nil {
		return err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return err
	}
	b, drv, err := e.backends.GetDriver(ctx, p.BackendID)
	if err != nil {
		return err
	}
	mirrorKey := "mirror/" + strings.TrimLeft(p.LocalRelPath, "/")
	res, err := drv.Put(ctx, mirrorKey, f, fi.Size())
	if err != nil {
		_ = e.store.UpdateBackendStatus(ctx, b.ID, meta.BackendStatusError, err.Error())
		_ = e.store.UpsertRemoteObject(ctx, &meta.RemoteObject{
			BackendID: p.BackendID, ObjectKey: p.ObjectKey, ObjectType: meta.ObjectTypeMirror,
			Size: fi.Size(), SHA256: p.SHA256, SyncState: meta.SyncFailed,
		})
		return err
	}
	now := time.Now().UTC()
	_ = e.store.UpdateBackendStatus(ctx, b.ID, meta.BackendStatusHealthy, "")
	if err := e.store.UpsertRemoteObject(ctx, &meta.RemoteObject{
		BackendID:  p.BackendID,
		ObjectKey:  p.ObjectKey,
		ObjectType: meta.ObjectTypeMirror,
		RemoteRef:  res.RemoteRef,
		Size:       res.Size,
		SHA256:     p.SHA256,
		SyncState:  meta.SyncSynced,
		VerifiedAt: &now,
	}); err != nil {
		return err
	}
	_ = e.store.AppendAuditLog(ctx, "worker", "BACKUP_MIRROR", p.NodePath, fmt.Sprintf("backend=%s size=%d", b.Name, res.Size))
	return nil
}

// ScanLocalDir indexes any files present directly on LocalDir that are not yet tracked in SQLite.
func (e *Engine) ScanLocalDir(ctx context.Context) error {
	root := e.cfg.Storage.LocalDir
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	return filepath.WalkDir(root, func(fp string, d fs.DirEntry, err error) error {
		if err != nil || fp == root {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rel, err := filepath.Rel(root, fp)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		vPath := meta.CleanPath("/" + relSlash)
		if d.IsDir() {
			_, err := e.store.EnsureDirChain(ctx, vPath)
			return err
		}
		if _, err := e.store.GetNodeByPath(ctx, vPath); err == nil {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		sum, err := hashFileSHA256(fp)
		if err != nil {
			return nil
		}
		_, _, err = e.store.UpsertFileVersion(ctx, vPath, info.Size(), sum, relSlash, info.ModTime())
		return err
	})
}

func hashFileSHA256(fp string) (string, error) {
	f, err := os.Open(fp)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
