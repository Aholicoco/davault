package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"github.com/davault/davault/internal/engine"
	"github.com/davault/davault/internal/meta"
	"github.com/davault/davault/internal/vfs"
)

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	stats, err := s.store.GetDashboardStats(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	backends, err := s.store.ListBackends(r.Context(), false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"stats":               stats,
		"backends":            backends,
		"webdav_prefix":       s.cfg.Server.WebDAVPrefix,
		"min_evict_replicas":  s.cfg.Backup.MinEvictReplicas,
		"small_file_thresh":   s.cfg.Backup.SmallFileThreshold,
		"pack_target_size":    s.cfg.Backup.PackTargetSize,
	})
}

func (s *Server) handleListFiles(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	if p == "" {
		p = "/"
	}
	cp := meta.CleanPath(p)
	entries, err := s.store.ListChildren(r.Context(), cp)
	if err != nil {
		if errors.Is(err, meta.ErrNotFound) {
			writeError(w, http.StatusNotFound, "directory not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if entries == nil {
		entries = []meta.NodeEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path":    cp,
		"entries": entries,
	})
}

func (s *Server) handleListVersions(w http.ResponseWriter, r *http.Request) {
	nodeID := r.PathValue("id")
	node, err := s.store.GetNodeByID(r.Context(), nodeID)
	if err != nil {
		writeError(w, http.StatusNotFound, "file not found")
		return
	}
	versions, err := s.store.ListVersionsByNode(r.Context(), nodeID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if versions == nil {
		versions = []meta.FileVersion{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"node":     node,
		"versions": versions,
	})
}

func (s *Server) handleDownloadFile(w http.ResponseWriter, r *http.Request) {
	nodeID := r.PathValue("id")
	node, err := s.store.GetNodeByID(r.Context(), nodeID)
	if err != nil || node.IsDir {
		writeError(w, http.StatusNotFound, "file not found")
		return
	}
	verID := r.URL.Query().Get("version_id")
	if verID == "" {
		verID = node.CurrentVersionID
	}
	ver, err := s.store.GetVersionByID(r.Context(), verID)
	if err != nil {
		writeError(w, http.StatusNotFound, "version not found")
		return
	}
	filename := node.Name
	if filename == "" {
		filename = "download"
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, strings.ReplaceAll(filename, `"`, "_")))
	w.Header().Set("Content-Length", fmt.Sprintf("%d", ver.Size))
	if err := s.engine.Recall.StreamVersion(r.Context(), ver.ID, w); err != nil {
		// Headers already sent if streaming started; log error.
		s.log.Warn("download stream failed", "node", node.Path, "version", ver.ID, "err", err)
	}
	_ = s.store.AppendAuditLog(r.Context(), currentUser(r.Context()).Username, "DOWNLOAD", node.Path, fmt.Sprintf("version=%d", ver.VersionNo))
}

func (s *Server) handleRestoreFile(w http.ResponseWriter, r *http.Request) {
	nodeID := r.PathValue("id")
	node, err := s.store.GetNodeByID(r.Context(), nodeID)
	if err != nil || node.IsDir {
		writeError(w, http.StatusNotFound, "file not found")
		return
	}
	var req struct {
		VersionID  string `json:"version_id"`
		Mode       string `json:"mode"` // "overwrite" | "rename" | "target_path"
		TargetPath string `json:"target_path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.VersionID == "" {
		req.VersionID = node.CurrentVersionID
	}
	ver, err := s.store.GetVersionByID(r.Context(), req.VersionID)
	if err != nil {
		writeError(w, http.StatusNotFound, "version not found")
		return
	}
	mode := req.Mode
	if mode == "" {
		mode = "overwrite"
	}

	var targetVPath string
	switch mode {
	case "overwrite":
		targetVPath = node.Path
	case "rename":
		dir := path.Dir(node.Path)
		ext := path.Ext(node.Name)
		base := strings.TrimSuffix(node.Name, ext)
		targetVPath = meta.CleanPath(path.Join(dir, fmt.Sprintf("%s_restored_v%d%s", base, ver.VersionNo, ext)))
	case "target_path":
		if strings.TrimSpace(req.TargetPath) == "" || strings.Contains(req.TargetPath, "..") {
			writeError(w, http.StatusBadRequest, "invalid target_path")
			return
		}
		targetVPath = meta.CleanPath(req.TargetPath)
	default:
		writeError(w, http.StatusBadRequest, "unsupported restore mode")
		return
	}

	targetRel := meta.RelPath(targetVPath)
	destPath, err := s.engine.Recall.RestoreVersionToLocal(r.Context(), ver.ID, targetRel)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	// Register restored bytes as active version at targetVPath while preserving historical versions.
	newNode, newVer, err := s.store.UpsertFileVersion(r.Context(), targetVPath, ver.Size, ver.SHA256, targetRel, time.Now().UTC())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.engine.NotifyWrite(targetVPath)
	_ = s.store.AppendAuditLog(r.Context(), currentUser(r.Context()).Username, "RESTORE", targetVPath, fmt.Sprintf("mode=%s from_version=%d", mode, ver.VersionNo))
	writeJSON(w, http.StatusOK, map[string]any{
		"node":      newNode,
		"version":   newVer,
		"dest_path": destPath,
	})
}

func (s *Server) handleEvictFile(w http.ResponseWriter, r *http.Request) {
	nodeID := r.PathValue("id")
	actor := currentUser(r.Context()).Username
	if err := s.engine.Recall.EvictLocalVersion(r.Context(), nodeID, actor); err != nil {
		if errors.Is(err, meta.ErrNotFound) {
			writeError(w, http.StatusNotFound, "file not found")
			return
		}
		if errors.Is(err, engine.ErrUnsafeToEvict) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "evicted"})
}

func (s *Server) handlePinFile(w http.ResponseWriter, r *http.Request) {
	nodeID := r.PathValue("id")
	var req struct {
		Pinned bool `json:"pinned"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := s.store.SetPinned(r.Context(), nodeID, req.Pinned); err != nil {
		if errors.Is(err, meta.ErrNotFound) {
			writeError(w, http.StatusNotFound, "node not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = s.store.AppendAuditLog(r.Context(), currentUser(r.Context()).Username, "PIN", nodeID, fmt.Sprintf("pinned=%v", req.Pinned))
	writeJSON(w, http.StatusOK, map[string]any{"pinned": req.Pinned})
}

func (s *Server) handleFlushBackup(w http.ResponseWriter, r *http.Request) {
	processed, err := s.engine.FlushNow(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = s.store.AppendAuditLog(r.Context(), currentUser(r.Context()).Username, "BACKUP_FLUSH", "", fmt.Sprintf("processed_jobs=%d", processed))
	writeJSON(w, http.StatusOK, map[string]any{
		"processed_jobs": processed,
	})
}

func (s *Server) userVFS(r *http.Request) *vfs.VFS {
	u := currentUser(r.Context())
	return vfs.New(s.store, s.engine, s.cfg.Storage.LocalDir, s.cfg.Storage.TempDir, u.WebDAVRoot, u.Username, u.CanWrite)
}

func (s *Server) handleUploadFile(w http.ResponseWriter, r *http.Request) {
	target := strings.TrimSpace(r.URL.Query().Get("path"))
	if target == "" || strings.Contains(target, "..") {
		writeError(w, http.StatusBadRequest, "invalid path")
		return
	}
	cp := meta.CleanPath(target)
	if cp == "/" {
		writeError(w, http.StatusBadRequest, "cannot overwrite root directory")
		return
	}
	v := s.userVFS(r)
	f, err := v.OpenFile(r.Context(), cp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			writeError(w, http.StatusForbidden, "write permission denied")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := io.Copy(f, r.Body); err != nil {
		_ = f.Close()
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := f.Close(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	node, err := s.store.GetNodeByPath(r.Context(), cp)
	if err != nil {
		writeJSON(w, http.StatusCreated, map[string]any{"path": cp})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"node": node})
}

func (s *Server) handleMkdir(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	cp := meta.CleanPath(strings.TrimSpace(req.Path))
	if cp == "/" || strings.Contains(req.Path, "..") {
		writeError(w, http.StatusBadRequest, "invalid directory path")
		return
	}
	v := s.userVFS(r)
	if err := v.Mkdir(r.Context(), cp, 0o755); err != nil {
		if errors.Is(err, os.ErrExist) {
			writeError(w, http.StatusConflict, "directory already exists")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"path": cp})
}

func (s *Server) handleDeleteFile(w http.ResponseWriter, r *http.Request) {
	nodeID := r.PathValue("id")
	node, err := s.store.GetNodeByID(r.Context(), nodeID)
	if err != nil {
		writeError(w, http.StatusNotFound, "node not found")
		return
	}
	v := s.userVFS(r)
	if err := v.RemoveAll(r.Context(), node.Path); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "path": node.Path})
}
