package engine

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/davault/davault/internal/crypto"
	"github.com/davault/davault/internal/meta"
	"github.com/davault/davault/internal/notify"
	"github.com/davault/davault/internal/storage"
	"github.com/google/uuid"
)

const (
	ManifestObjectKey     = "manifests/latest.dvman"
	metaLastManifestAt    = "last_manifest_backup_at"
	metaLastManifestCount = "last_manifest_backends"
	metaLastManifestError = "last_manifest_error"
)

type ManifestStatus struct {
	LastBackupAt string `json:"last_backup_at"`
	BackendCount int    `json:"backend_count"`
	LastError    string `json:"last_error"`
}

type ManifestBackupResult struct {
	CreatedAt time.Time         `json:"created_at"`
	Size      int               `json:"size"`
	Uploaded  []string          `json:"uploaded"`
	Errors    map[string]string `json:"errors,omitempty"`
}

type RecoveryRequest struct {
	BackendID      string         `json:"backend_id"`       // optional: use existing backend
	Name           string         `json:"name"`             // display name if creating new backend
	DriverType     string         `json:"driver_type"`      // telegram / onedrive / gdrive / s3 / webdav / localfs
	Layout         string         `json:"layout"`           // default PACK_ENC
	Priority       int            `json:"priority"`         // default 10
	Config         map[string]any `json:"config"`           // raw driver config when creating transient driver
	MasterPassword string         `json:"master_password"`  // passphrase used when manifest was encrypted
	MatchBackendID string         `json:"match_backend_id"` // optional explicit backend ID from manifest to remap
}

type ManifestPreview struct {
	CreatedAt     time.Time                  `json:"created_at"`
	NodeCount     int                        `json:"node_count"`
	VersionCount  int                        `json:"version_count"`
	ChunkCount    int                        `json:"chunk_count"`
	ObjectCount   int                        `json:"object_count"`
	RuleCount     int                        `json:"rule_count"`
	Backends      []meta.ManifestBackendMeta `json:"backends"`
	SamplePaths   []string                   `json:"sample_paths"`
	MatchedIDHint string                     `json:"matched_id_hint"`
}

type ManifestApplyResult struct {
	RecoveryBackendID string                    `json:"recovery_backend_id"`
	MatchedManifestID string                    `json:"matched_manifest_id"`
	Stats             *meta.ManifestImportStats `json:"stats"`
}

func (e *Engine) GetManifestStatus(ctx context.Context) ManifestStatus {
	var st ManifestStatus
	st.LastBackupAt, _, _ = e.store.GetMeta(ctx, metaLastManifestAt)
	if cntStr, ok, _ := e.store.GetMeta(ctx, metaLastManifestCount); ok {
		var c int
		_, _ = fmt.Sscanf(cntStr, "%d", &c)
		st.BackendCount = c
	}
	st.LastError, _, _ = e.store.GetMeta(ctx, metaLastManifestError)
	return st
}

// BackupManifestNow exports the full metadata snapshot, compresses & encrypts it as DVM1,
// and uploads it to all enabled backends (pinning on Telegram).
func (e *Engine) BackupManifestNow(ctx context.Context) (*ManifestBackupResult, error) {
	backends, err := e.store.ListBackends(ctx, true)
	if err != nil {
		return nil, err
	}
	if len(backends) == 0 {
		return nil, errors.New("no enabled backends to backup manifest")
	}

	md, err := e.store.ExportManifestData(ctx)
	if err != nil {
		return nil, err
	}
	plainJSON, err := json.Marshal(md)
	if err != nil {
		return nil, err
	}
	blob, err := e.cipher.EncryptManifest(plainJSON)
	if err != nil {
		return nil, err
	}

	res := &ManifestBackupResult{
		CreatedAt: md.CreatedAt,
		Size:      len(blob),
		Errors:    make(map[string]string),
	}

	for _, b := range backends {
		_, drv, err := e.backends.GetDriver(ctx, b.ID)
		if err != nil {
			res.Errors[b.Name] = err.Error()
			continue
		}
		if pinner, ok := drv.(storage.ManifestPinner); ok {
			if _, err := pinner.PutPinnedManifest(ctx, blob); err != nil {
				res.Errors[b.Name] = err.Error()
				continue
			}
		} else {
			if _, err := drv.Put(ctx, ManifestObjectKey, bytes.NewReader(blob), int64(len(blob))); err != nil {
				res.Errors[b.Name] = err.Error()
				continue
			}
		}
		res.Uploaded = append(res.Uploaded, b.Name)
	}

	var errSummary string
	if len(res.Errors) > 0 {
		var parts []string
		for name, msg := range res.Errors {
			parts = append(parts, fmt.Sprintf("%s: %s", name, msg))
		}
		errSummary = strings.Join(parts, "; ")
	}
	if len(res.Uploaded) > 0 {
		_ = e.store.SetMeta(ctx, metaLastManifestAt, md.CreatedAt.Format(time.RFC3339))
		_ = e.store.SetMeta(ctx, metaLastManifestCount, fmt.Sprintf("%d", len(res.Uploaded)))
	}
	_ = e.store.SetMeta(ctx, metaLastManifestError, errSummary)
	_ = e.store.AppendAuditLog(ctx, "system", "MANIFEST_BACKUP", ManifestObjectKey, fmt.Sprintf("size=%d uploaded=%d failed=%d", len(blob), len(res.Uploaded), len(res.Errors)))

	if len(res.Uploaded) == 0 {
		return res, fmt.Errorf("manifest backup failed on all backends: %s", errSummary)
	}
	return res, nil
}

func (e *Engine) fetchManifestFromRequest(ctx context.Context, req RecoveryRequest) (blob []byte, rawCfg []byte, drvType string, err error) {
	var drv storage.BackendDriver
	var shouldClose bool

	if strings.TrimSpace(req.BackendID) != "" {
		b, d, gerr := e.backends.GetDriver(ctx, req.BackendID)
		if gerr != nil {
			return nil, nil, "", gerr
		}
		drv = d
		drvType = b.DriverType
		rawCfg, _ = e.cipher.DecryptSecret(b.EncryptedConfig)
	} else {
		drvType = strings.ToLower(strings.TrimSpace(req.DriverType))
		if drvType == "" {
			return nil, nil, "", errors.New("driver_type or backend_id is required")
		}
		rawCfg, err = json.Marshal(req.Config)
		if err != nil {
			return nil, nil, "", err
		}
		drv, err = e.backends.BuildTransientDriver(drvType, rawCfg)
		if err != nil {
			return nil, nil, "", err
		}
		shouldClose = true
	}
	if shouldClose {
		defer drv.Close()
	}

	if pinner, ok := drv.(storage.ManifestPinner); ok {
		blob, err = pinner.GetPinnedManifest(ctx)
		if err != nil {
			return nil, nil, "", err
		}
		return blob, rawCfg, drvType, nil
	}

	rc, err := drv.GetRange(ctx, ManifestObjectKey, "", 0, 0)
	if err != nil {
		return nil, nil, "", fmt.Errorf("fetch %s: %w", ManifestObjectKey, err)
	}
	defer rc.Close()
	blob, err = io.ReadAll(rc)
	if err != nil {
		return nil, nil, "", err
	}
	return blob, rawCfg, drvType, nil
}

func pickMatchedManifestBackendID(req RecoveryRequest, drvType string, backends []meta.ManifestBackendMeta) string {
	if req.MatchBackendID != "" {
		return req.MatchBackendID
	}
	for _, b := range backends {
		if req.Name != "" && b.Name == req.Name && strings.EqualFold(b.DriverType, drvType) {
			return b.ID
		}
	}
	for _, b := range backends {
		if strings.EqualFold(b.DriverType, drvType) {
			return b.ID
		}
	}
	return ""
}

// PreviewRemoteManifest downloads and decrypts a remote DVM1 snapshot without modifying local state.
func (e *Engine) PreviewRemoteManifest(ctx context.Context, req RecoveryRequest) (*ManifestPreview, error) {
	if strings.TrimSpace(req.MasterPassword) == "" {
		return nil, errors.New("master_password is required")
	}
	blob, _, drvType, err := e.fetchManifestFromRequest(ctx, req)
	if err != nil {
		return nil, err
	}
	_, plainJSON, _, err := crypto.DecryptManifest(req.MasterPassword, blob)
	if err != nil {
		return nil, err
	}
	var md meta.ManifestData
	if err := json.Unmarshal(plainJSON, &md); err != nil {
		return nil, fmt.Errorf("decode manifest json: %w", err)
	}

	var samples []string
	for _, n := range md.Nodes {
		if !n.IsDir && n.DeletedAt == nil && len(samples) < 15 {
			samples = append(samples, n.Path)
		}
	}
	return &ManifestPreview{
		CreatedAt:     md.CreatedAt,
		NodeCount:     len(md.Nodes),
		VersionCount:  len(md.FileVersions),
		ChunkCount:    len(md.DataChunks),
		ObjectCount:   len(md.RemoteObjects),
		RuleCount:     len(md.RoutingRules),
		Backends:      md.Backends,
		SamplePaths:   samples,
		MatchedIDHint: pickMatchedManifestBackendID(req, drvType, md.Backends),
	}, nil
}

// adoptRecoveredCipher switches the running server's cipher to the manifest's salt & master key,
// re-encrypting existing backend configs and alert settings seamlessly.
func (e *Engine) adoptRecoveredCipher(ctx context.Context, recovered *crypto.Cipher, salt []byte) error {
	existingBackends, err := e.store.ListBackends(ctx, false)
	if err != nil {
		return err
	}
	decryptedBackends := make(map[string][]byte, len(existingBackends))
	for _, b := range existingBackends {
		if plain, derr := e.cipher.DecryptSecret(b.EncryptedConfig); derr == nil {
			decryptedBackends[b.ID] = plain
		}
	}
	var oldAlertRaw []byte
	if enc, ok, _ := e.store.GetMeta(ctx, notify.MetaKeyAlertConfig); ok && enc != "" {
		if plain, derr := e.cipher.DecryptSecret(enc); derr == nil {
			oldAlertRaw = plain
		}
	}

	e.cipher.Adopt(recovered)

	sentinel, err := e.cipher.KeyCheckSentinel()
	if err != nil {
		return err
	}
	if err := e.store.SetMeta(ctx, "kdf_salt", base64.StdEncoding.EncodeToString(salt)); err != nil {
		return err
	}
	if err := e.store.SetMeta(ctx, "key_check", sentinel); err != nil {
		return err
	}
	for _, b := range existingBackends {
		if plain, ok := decryptedBackends[b.ID]; ok {
			enc, err := e.cipher.EncryptSecret(plain)
			if err != nil {
				return err
			}
			b.EncryptedConfig = enc
			if err := e.store.UpdateBackend(ctx, &b); err != nil {
				return err
			}
		}
	}
	if e.notifier != nil && len(oldAlertRaw) > 0 {
		_ = e.notifier.Reencrypt(ctx, oldAlertRaw)
	}
	e.backends.InvalidateAll()
	return nil
}

// ApplyRemoteManifest performs bare-metal index restoration from a remote DVM1 snapshot.
func (e *Engine) ApplyRemoteManifest(ctx context.Context, req RecoveryRequest) (*ManifestApplyResult, error) {
	if strings.TrimSpace(req.MasterPassword) == "" {
		return nil, errors.New("master_password is required")
	}
	blob, rawCfg, drvType, err := e.fetchManifestFromRequest(ctx, req)
	if err != nil {
		return nil, err
	}
	salt, plainJSON, recoveredCipher, err := crypto.DecryptManifest(req.MasterPassword, blob)
	if err != nil {
		return nil, err
	}
	var md meta.ManifestData
	if err := json.Unmarshal(plainJSON, &md); err != nil {
		return nil, fmt.Errorf("decode manifest json: %w", err)
	}

	if err := e.adoptRecoveredCipher(ctx, recoveredCipher, salt); err != nil {
		return nil, err
	}

	matchedID := pickMatchedManifestBackendID(req, drvType, md.Backends)

	var recBackend *meta.RemoteBackend
	if strings.TrimSpace(req.BackendID) != "" {
		b, err := e.store.GetBackendByID(ctx, req.BackendID)
		if err != nil {
			return nil, err
		}
		recBackend = b
	} else {
		encCfg, err := e.cipher.EncryptSecret(rawCfg)
		if err != nil {
			return nil, err
		}
		name := strings.TrimSpace(req.Name)
		if name == "" {
			name = "recovered-" + drvType
		}
		layout := req.Layout
		if layout == "" {
			layout = meta.LayoutPackEnc
		}
		priority := req.Priority
		if priority <= 0 {
			priority = 10
		}
		id := matchedID
		if id == "" {
			id = uuid.NewString()
		}
		recBackend = &meta.RemoteBackend{
			ID:              id,
			Name:            name,
			DriverType:      drvType,
			Layout:          layout,
			Priority:        priority,
			EncryptedConfig: encCfg,
			Enabled:         true,
			Status:          meta.BackendStatusHealthy,
		}
	}

	stats, err := e.store.ImportManifestData(ctx, &md, recBackend, matchedID, e.cfg.Storage.LocalDir)
	if err != nil {
		return nil, err
	}
	e.backends.InvalidateAll()
	_ = e.store.AppendAuditLog(ctx, "system", "MANIFEST_RECOVERY", recBackend.Name, fmt.Sprintf("nodes=%d versions=%d chunks=%d objects=%d", stats.NodesImported, stats.VersionsImported, stats.ChunksImported, stats.ObjectsImported))
	return &ManifestApplyResult{
		RecoveryBackendID: recBackend.ID,
		MatchedManifestID: matchedID,
		Stats:             stats,
	}, nil
}
