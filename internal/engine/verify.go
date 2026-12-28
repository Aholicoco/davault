package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/davault/davault/internal/crypto"
	"github.com/davault/davault/internal/meta"
	"github.com/davault/davault/internal/storage"
)

type VerifyRunResult struct {
	RanAt         time.Time `json:"ran_at"`
	FullDecrypt   bool      `json:"full_decrypt"`
	Checked       int       `json:"checked"`
	Healthy       int       `json:"healthy"`
	Corrupted     int       `json:"corrupted"`
	Healed        int       `json:"healed"`
	Unrecoverable int       `json:"unrecoverable"`
	Details       []string  `json:"details,omitempty"`
}

// RunVerifyNow scrubs remote objects across enabled backends (Stat size check, plus full AEAD decryption
// & SHA-256 verification when fullDecrypt is enabled) and automatically heals corrupted replicas from healthy peers.
func (e *Engine) RunVerifyNow(ctx context.Context, fullDecrypt bool) (*VerifyRunResult, error) {
	pol := e.GetMaintenancePolicy(ctx)
	res := &VerifyRunResult{
		RanAt:       time.Now().UTC(),
		FullDecrypt: fullDecrypt,
	}

	targets, err := e.store.ListRemoteObjectsForVerify(ctx, 500)
	if err != nil {
		return nil, err
	}

	for _, t := range targets {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		res.Checked++
		e.Metrics.VerifyCheckedTotal.Add(1)

		verifyErr := e.verifyOneTarget(ctx, t, fullDecrypt)
		if verifyErr == nil {
			now := time.Now().UTC()
			_ = e.store.UpdateRemoteObjectVerifyState(ctx, t.ID, meta.SyncSynced, &now)
			res.Healthy++
			continue
		}

		res.Corrupted++
		e.Metrics.VerifyCorruptTotal.Add(1)
		_ = e.store.UpdateRemoteObjectVerifyState(ctx, t.ID, meta.SyncFailed, nil)
		msg := fmt.Sprintf("[%s] %s 校验失败: %v", t.BackendName, t.ObjectKey, verifyErr)
		res.Details = append(res.Details, msg)

		if pol.VerifyAutoHeal {
			if healErr := e.healTarget(ctx, t); healErr == nil {
				res.Healed++
				e.Metrics.VerifyHealedTotal.Add(1)
				res.Details = append(res.Details, fmt.Sprintf("[%s] %s 已从健康副本自动修复", t.BackendName, t.ObjectKey))
				_ = e.store.AppendAuditLog(ctx, "maintenance", "SELF_HEAL", t.ObjectKey, "backend="+t.BackendName)
				continue
			} else {
				res.Unrecoverable++
				failMsg := fmt.Sprintf("[%s] %s 自愈失败: %v", t.BackendName, t.ObjectKey, healErr)
				res.Details = append(res.Details, failMsg)
				if e.notifier != nil {
					_ = e.notifier.Send(ctx, "远端备份损坏且无法自动修复", msg+"\n"+failMsg)
				}
			}
		} else {
			res.Unrecoverable++
			if e.notifier != nil {
				_ = e.notifier.Send(ctx, "远端备份完整性校验失败", msg)
			}
		}
	}

	e.saveLastOpResult(ctx, metaKeyLastVerifyResult, res)
	_ = e.store.AppendAuditLog(ctx, "maintenance", "VERIFY_SCRUB", "", fmt.Sprintf("full=%v checked=%d healthy=%d corrupt=%d healed=%d unrecoverable=%d",
		fullDecrypt, res.Checked, res.Healthy, res.Corrupted, res.Healed, res.Unrecoverable))
	return res, nil
}

func (e *Engine) verifyOneTarget(ctx context.Context, t meta.VerifyTarget, fullDecrypt bool) error {
	_, drv, err := e.backends.GetDriver(ctx, t.BackendID)
	if err != nil {
		return err
	}
	sz, err := drv.Stat(ctx, t.ObjectKey, t.RemoteRef)
	if err != nil {
		return fmt.Errorf("stat failed: %w", err)
	}
	if t.Size > 0 && sz >= 0 && sz != t.Size {
		return fmt.Errorf("size mismatch: remote=%d expected=%d", sz, t.Size)
	}
	if !fullDecrypt {
		return nil
	}

	if t.ObjectType == meta.ObjectTypeMirror {
		return e.verifyMirrorObject(ctx, drv, t)
	}
	return e.verifyChunkedObject(ctx, drv, t)
}

func (e *Engine) verifyMirrorObject(ctx context.Context, drv storage.BackendDriver, t meta.VerifyTarget) error {
	rc, err := drv.GetRange(ctx, t.ObjectKey, t.RemoteRef, 0, 0)
	if err != nil {
		return fmt.Errorf("get mirror failed: %w", err)
	}
	defer rc.Close()
	h := sha256.New()
	if _, err := io.Copy(h, rc); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if t.SHA256 != "" && got != t.SHA256 {
		return fmt.Errorf("mirror sha256 mismatch: got %s want %s", got, t.SHA256)
	}
	return nil
}

func (e *Engine) verifyChunkedObject(ctx context.Context, drv storage.BackendDriver, t meta.VerifyTarget) error {
	rc, err := drv.GetRange(ctx, t.ObjectKey, t.RemoteRef, 0, 0)
	if err != nil {
		return fmt.Errorf("download object failed: %w", err)
	}

	tmp, err := os.CreateTemp("", "davault-verify-*.bin")
	if err != nil {
		rc.Close()
		return err
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}()

	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(tmp, hasher), rc)
	rc.Close()
	if copyErr != nil {
		return fmt.Errorf("read object failed: %w", copyErr)
	}
	if t.Size > 0 && written != t.Size {
		return fmt.Errorf("downloaded size mismatch: got %d want %d", written, t.Size)
	}
	if t.SHA256 != "" {
		gotSHA := hex.EncodeToString(hasher.Sum(nil))
		if gotSHA != t.SHA256 {
			return fmt.Errorf("object sha256 mismatch: got %s want %s", gotSHA, t.SHA256)
		}
	}

	chunks, err := e.store.ListChunksByObjectKey(ctx, t.ObjectKey)
	if err != nil {
		return err
	}
	for _, ch := range chunks {
		if ch.CipherSize < crypto.NonceLen+16 {
			return fmt.Errorf("chunk %s invalid cipher size %d", ch.ID, ch.CipherSize)
		}
		buf := make([]byte, ch.CipherSize)
		if _, err := tmp.ReadAt(buf, ch.Offset); err != nil {
			return fmt.Errorf("read chunk %s at offset %d failed: %w", ch.ID, ch.Offset, err)
		}
		nonce := buf[:crypto.NonceLen]
		ct := buf[crypto.NonceLen:]
		payload, err := e.cipher.DecryptBlock(ch.ObjectKey, ch.ChunkIndex, ch.RawSize, nonce, ct)
		if err != nil {
			return fmt.Errorf("chunk %s decrypt failed: %w", ch.ID, err)
		}
		plain, err := crypto.Decompress(ch.Compression, payload)
		if err != nil {
			return fmt.Errorf("chunk %s decompress failed: %w", ch.ID, err)
		}
		sum := sha256.Sum256(plain)
		if hex.EncodeToString(sum[:]) != ch.ChunkSHA256 {
			return fmt.Errorf("chunk %s sha256 mismatch", ch.ID)
		}
	}
	return nil
}

func (e *Engine) healTarget(ctx context.Context, t meta.VerifyTarget) error {
	_, drv, err := e.backends.GetDriver(ctx, t.BackendID)
	if err != nil {
		return err
	}

	if t.ObjectType == meta.ObjectTypeMirror {
		verID := strings.TrimPrefix(t.ObjectKey, "mirror:")
		ver, err := e.store.GetVersionByID(ctx, verID)
		if err != nil {
			return err
		}
		localFile := e.localPath(ver.LocalRelPath)
		f, err := os.Open(localFile)
		if err != nil {
			return fmt.Errorf("local copy unavailable to heal mirror: %w", err)
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			return err
		}
		mirrorKey := "mirror/" + strings.TrimLeft(ver.LocalRelPath, "/")
		putRes, err := drv.Put(ctx, mirrorKey, f, fi.Size())
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		return e.store.UpsertRemoteObject(ctx, &meta.RemoteObject{
			BackendID:  t.BackendID,
			ObjectKey:  t.ObjectKey,
			ObjectType: t.ObjectType,
			RemoteRef:  putRes.RemoteRef,
			Size:       putRes.Size,
			SHA256:     t.SHA256,
			SyncState:  meta.SyncSynced,
			VerifiedAt: &now,
		})
	}

	// For PACK/CHUNK objects: fetch intact bytes from another healthy synced peer backend and re-upload.
	stage := e.stagePath(t.ObjectKey)
	if err := e.restageObjectFromPeer(ctx, t.ObjectKey, stage); err != nil {
		return err
	}
	defer os.Remove(stage)

	if t.SHA256 != "" {
		fCheck, err := os.Open(stage)
		if err != nil {
			return err
		}
		h := sha256.New()
		_, copyErr := io.Copy(h, fCheck)
		fCheck.Close()
		if copyErr != nil {
			return copyErr
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != t.SHA256 {
			return fmt.Errorf("peer copy also corrupted (sha256 mismatch: got %s want %s)", got, t.SHA256)
		}
	}

	f, err := os.Open(stage)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	putRes, err := drv.Put(ctx, t.ObjectKey, f, fi.Size())
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	return e.store.UpsertRemoteObject(ctx, &meta.RemoteObject{
		BackendID:  t.BackendID,
		ObjectKey:  t.ObjectKey,
		ObjectType: t.ObjectType,
		RemoteRef:  putRes.RemoteRef,
		Size:       putRes.Size,
		SHA256:     t.SHA256,
		SyncState:  meta.SyncSynced,
		VerifiedAt: &now,
	})
}
