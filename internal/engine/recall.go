package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/davault/davault/internal/crypto"
	"github.com/davault/davault/internal/meta"
	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"
)

var (
	ErrUnsafeToEvict = errors.New("unsafe to evict local file")
)

// RecallManager handles streaming decryption, singleflight local rehydration, failover, and safe eviction.
type RecallManager struct {
	store            *meta.Store
	cipher           *crypto.Cipher
	backends         *BackendManager
	localDir         string
	tempDir          string
	minEvictReplicas int
	metrics          *Metrics
	sf               singleflight.Group
}

func NewRecallManager(store *meta.Store, cipher *crypto.Cipher, backends *BackendManager, localDir, tempDir string, minEvictReplicas int) *RecallManager {
	if minEvictReplicas < 1 {
		minEvictReplicas = 1
	}
	return &RecallManager{
		store:            store,
		cipher:           cipher,
		backends:         backends,
		localDir:         localDir,
		tempDir:          tempDir,
		minEvictReplicas: minEvictReplicas,
	}
}

func (r *RecallManager) SetMetrics(m *Metrics) {
	r.metrics = m
}

func (r *RecallManager) localPath(relPath string) string {
	return filepath.Join(r.localDir, filepath.FromSlash(relPath))
}

// StreamVersion writes plaintext bytes of versionID to w.
// Prefers local HOT copy if intact; otherwise fetches from priority-ordered remote backends with failover.
func (r *RecallManager) StreamVersion(ctx context.Context, versionID string, w io.Writer) error {
	ver, err := r.store.GetVersionByID(ctx, versionID)
	if err != nil {
		return err
	}

	if ver.LocalState == meta.LocalStateHot && ver.LocalRelPath != "" {
		lp := r.localPath(ver.LocalRelPath)
		if f, err := os.Open(lp); err == nil {
			defer f.Close()
			_, err = io.Copy(w, f)
			return err
		}
	}

	// Remote recall path: chunks/packs first, fallback to mirror objects.
	chunks, err := r.store.GetChunksByVersion(ctx, versionID)
	if err != nil {
		return err
	}
	if len(chunks) > 0 {
		for _, ch := range chunks {
			plain, err := r.fetchAndDecryptChunk(ctx, ch)
			if err != nil {
				return err
			}
			if _, err := w.Write(plain); err != nil {
				return err
			}
		}
		return nil
	}

	// Fallback: try mirror object.
	return r.streamFromMirror(ctx, ver, w)
}

func (r *RecallManager) fetchAndDecryptChunk(ctx context.Context, ch meta.DataChunk) ([]byte, error) {
	cands, err := r.store.GetSyncedRemoteObjectsByKey(ctx, ch.ObjectKey)
	if err != nil {
		return nil, err
	}
	if len(cands) == 0 {
		return nil, fmt.Errorf("no synced remote backend available for object %s", ch.ObjectKey)
	}

	var errs []string
	for _, c := range cands {
		drv, err := r.backends.GetDriverFromCandidate(c)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", c.BackendName, err))
			continue
		}
		rc, err := drv.GetRange(ctx, c.ObjectKey, c.RemoteRef, ch.Offset, ch.CipherSize)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", c.BackendName, err))
			continue
		}
		buf, readErr := io.ReadAll(rc)
		rc.Close()
		if readErr != nil {
			errs = append(errs, fmt.Sprintf("%s read: %v", c.BackendName, readErr))
			continue
		}
		if int64(len(buf)) < crypto.NonceLen+16 || int64(len(buf)) != ch.CipherSize {
			errs = append(errs, fmt.Sprintf("%s short/corrupt slice: got %d want %d", c.BackendName, len(buf), ch.CipherSize))
			continue
		}
		nonce := buf[:crypto.NonceLen]
		ct := buf[crypto.NonceLen:]
		payload, err := r.cipher.DecryptBlock(ch.ObjectKey, ch.ChunkIndex, ch.RawSize, nonce, ct)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s decrypt: %v", c.BackendName, err))
			continue
		}
		plain, err := crypto.Decompress(ch.Compression, payload)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s decompress: %v", c.BackendName, err))
			continue
		}
		sum := sha256.Sum256(plain)
		if hex.EncodeToString(sum[:]) != ch.ChunkSHA256 {
			errs = append(errs, fmt.Sprintf("%s sha256 mismatch", c.BackendName))
			continue
		}
		return plain, nil
	}
	return nil, fmt.Errorf("all backends failed for %s: %s", ch.ObjectKey, strings.Join(errs, "; "))
}

func (r *RecallManager) streamFromMirror(ctx context.Context, ver *meta.FileVersion, w io.Writer) error {
	cands, err := r.store.GetSyncedRemoteObjectsByKey(ctx, "mirror:"+ver.ID)
	if err != nil {
		return err
	}
	if len(cands) == 0 {
		return fmt.Errorf("no synced pack/chunk or mirror replica found for version %s", ver.ID)
	}
	var errs []string
	for _, c := range cands {
		drv, err := r.backends.GetDriverFromCandidate(c)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", c.BackendName, err))
			continue
		}
		rc, err := drv.GetRange(ctx, c.ObjectKey, c.RemoteRef, 0, 0)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", c.BackendName, err))
			continue
		}
		_, copyErr := io.Copy(w, rc)
		rc.Close()
		if copyErr != nil {
			errs = append(errs, fmt.Sprintf("%s read: %v", c.BackendName, copyErr))
			continue
		}
		return nil
	}
	return fmt.Errorf("all mirror backends failed for version %s: %s", ver.ID, strings.Join(errs, "; "))
}

// RestoreVersionToLocal recalls versionID onto local disk using singleflight deduplication and SHA-256 verification.
// If targetRelPath is empty, restores in-place to the node's current path (ver.LocalRelPath) and flips local_state to HOT.
func (r *RecallManager) RestoreVersionToLocal(ctx context.Context, versionID string, targetRelPath string) (string, error) {
	sfKey := versionID + "|" + targetRelPath
	val, err, _ := r.sf.Do(sfKey, func() (any, error) {
		return r.restoreOnce(ctx, versionID, targetRelPath)
	})
	if err != nil {
		if r.metrics != nil {
			r.metrics.RecallErrorsTotal.Add(1)
		}
		return "", err
	}
	if r.metrics != nil {
		r.metrics.RecallsTotal.Add(1)
	}
	return val.(string), nil
}

func (r *RecallManager) restoreOnce(ctx context.Context, versionID string, targetRelPath string) (string, error) {
	ver, err := r.store.GetVersionByID(ctx, versionID)
	if err != nil {
		return "", err
	}
	inPlace := targetRelPath == ""
	rel := targetRelPath
	if inPlace {
		rel = ver.LocalRelPath
	}
	if rel == "" {
		return "", errors.New("cannot determine restore target path")
	}

	destPath := r.localPath(rel)
	if err := os.MkdirAll(r.tempDir, 0o755); err != nil {
		return "", err
	}
	tmpPath := filepath.Join(r.tempDir, "recall_"+uuid.NewString())
	tmpFile, err := os.Create(tmpPath)
	if err != nil {
		return "", err
	}
	cleanup := func() {
		tmpFile.Close()
		_ = os.Remove(tmpPath)
	}

	hasher := sha256.New()
	mw := io.MultiWriter(tmpFile, hasher)

	// Force remote recall when restoring a historical version or evicted file.
	if err := r.streamRemoteOnly(ctx, ver, mw); err != nil {
		// If remote is unavailable but local file happens to be intact and not evicted, fallback only for in-place check.
		cleanup()
		return "", err
	}

	actualSHA := hex.EncodeToString(hasher.Sum(nil))
	if ver.SHA256 != "" && actualSHA != ver.SHA256 {
		cleanup()
		return "", fmt.Errorf("restored sha256 mismatch: got %s want %s", actualSHA, ver.SHA256)
	}
	if err := tmpFile.Sync(); err != nil {
		cleanup()
		return "", err
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}

	if inPlace {
		if err := r.store.UpdateLocalState(ctx, ver.ID, meta.LocalStateHot); err != nil {
			return "", err
		}
		_ = r.store.AppendAuditLog(ctx, "system", "RECALL", "/"+rel, fmt.Sprintf("version=%d sha256=%s", ver.VersionNo, actualSHA[:12]))
	}
	return destPath, nil
}

func (r *RecallManager) streamRemoteOnly(ctx context.Context, ver *meta.FileVersion, w io.Writer) error {
	chunks, err := r.store.GetChunksByVersion(ctx, ver.ID)
	if err != nil {
		return err
	}
	if len(chunks) > 0 {
		for _, ch := range chunks {
			plain, err := r.fetchAndDecryptChunk(ctx, ch)
			if err != nil {
				return err
			}
			if _, err := w.Write(plain); err != nil {
				return err
			}
		}
		return nil
	}
	return r.streamFromMirror(ctx, ver, w)
}

// EvictLocalVersion removes the local physical file only after enforcing pinning and minimum replica guards.
func (r *RecallManager) EvictLocalVersion(ctx context.Context, nodeID string, actor string) error {
	node, err := r.store.GetNodeByID(ctx, nodeID)
	if err != nil {
		return err
	}
	if node.IsDir {
		return fmt.Errorf("%w: directory cannot be evicted", ErrUnsafeToEvict)
	}
	if node.Pinned {
		return fmt.Errorf("%w: file is pinned", ErrUnsafeToEvict)
	}
	if node.CurrentVersionID == "" {
		return fmt.Errorf("%w: file has no version metadata", ErrUnsafeToEvict)
	}
	ver, err := r.store.GetVersionByID(ctx, node.CurrentVersionID)
	if err != nil {
		return err
	}
	synced, err := r.store.CountSyncedReplicas(ctx, ver.ID)
	if err != nil {
		return err
	}
	if synced < r.minEvictReplicas {
		return fmt.Errorf("%w: synced replicas %d < required %d", ErrUnsafeToEvict, synced, r.minEvictReplicas)
	}

	if ver.LocalRelPath != "" {
		if err := os.Remove(r.localPath(ver.LocalRelPath)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := r.store.UpdateLocalState(ctx, ver.ID, meta.LocalStateCold); err != nil {
		return err
	}
	_ = r.store.AppendAuditLog(ctx, actor, "EVICT", node.Path, fmt.Sprintf("version=%d synced_replicas=%d", ver.VersionNo, synced))
	return nil
}
