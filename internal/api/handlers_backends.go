package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/davault/davault/internal/meta"
	"github.com/davault/davault/internal/storage"
)

type backendView struct {
	meta.RemoteBackend
	Config map[string]any `json:"config"`
}

func (s *Server) toBackendView(b meta.RemoteBackend) backendView {
	v := backendView{
		RemoteBackend: b,
		Config:        map[string]any{},
	}
	if plain, err := s.cipher.DecryptSecret(b.EncryptedConfig); err == nil {
		if masked, err := storage.MaskConfig(b.DriverType, plain); err == nil {
			v.Config = masked
		}
	}
	return v
}

func (s *Server) handleListBackends(w http.ResponseWriter, r *http.Request) {
	backends, err := s.store.ListBackends(r.Context(), false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]backendView, 0, len(backends))
	for _, b := range backends {
		out = append(out, s.toBackendView(b))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"backends":  out,
		"supported": s.engine.Backends().Registry().SupportedTypes(),
	})
}

func (s *Server) handleCreateBackend(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name       string         `json:"name"`
		DriverType string         `json:"driver_type"`
		Layout     string         `json:"layout"`
		Priority   int            `json:"priority"`
		Enabled    *bool          `json:"enabled"`
		Config     map[string]any `json:"config"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.DriverType = strings.ToLower(strings.TrimSpace(req.DriverType))
	if req.Name == "" || req.DriverType == "" {
		writeError(w, http.StatusBadRequest, "name and driver_type are required")
		return
	}
	if req.Layout == "" {
		req.Layout = meta.LayoutPackEnc
	}
	if req.Layout != meta.LayoutPackEnc && req.Layout != meta.LayoutMirror {
		writeError(w, http.StatusBadRequest, "layout must be PACK_ENC or MIRROR")
		return
	}
	if req.Priority <= 0 {
		req.Priority = 100
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	rawCfg, err := json.Marshal(req.Config)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid config object")
		return
	}
	// Validate driver configuration before persisting.
	drv, err := s.engine.Backends().Registry().Build(req.DriverType, rawCfg)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	_ = drv.Close()

	encCfg, err := s.cipher.EncryptSecret(rawCfg)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	b := &meta.RemoteBackend{
		Name:            req.Name,
		DriverType:      req.DriverType,
		Layout:          req.Layout,
		Priority:        req.Priority,
		EncryptedConfig: encCfg,
		Enabled:         enabled,
		Status:          meta.BackendStatusUnknown,
	}
	if err := s.store.CreateBackend(r.Context(), b); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	_ = s.store.AppendAuditLog(r.Context(), currentUser(r.Context()).Username, "BACKEND_CREATE", b.Name, "driver="+b.DriverType)
	writeJSON(w, http.StatusCreated, s.toBackendView(*b))
}

func (s *Server) handleUpdateBackend(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	existing, err := s.store.GetBackendByID(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, "backend not found")
		return
	}
	var req struct {
		Name     *string        `json:"name"`
		Layout   *string        `json:"layout"`
		Priority *int           `json:"priority"`
		Enabled  *bool          `json:"enabled"`
		Config   map[string]any `json:"config"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Name != nil && strings.TrimSpace(*req.Name) != "" {
		existing.Name = strings.TrimSpace(*req.Name)
	}
	if req.Layout != nil && (*req.Layout == meta.LayoutPackEnc || *req.Layout == meta.LayoutMirror) {
		existing.Layout = *req.Layout
	}
	if req.Priority != nil && *req.Priority > 0 {
		existing.Priority = *req.Priority
	}
	if req.Enabled != nil {
		existing.Enabled = *req.Enabled
	}
	if req.Config != nil {
		oldPlain, _ := s.cipher.DecryptSecret(existing.EncryptedConfig)
		incomingRaw, err := json.Marshal(req.Config)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid config")
			return
		}
		merged, err := storage.MergeSecrets(existing.DriverType, oldPlain, incomingRaw)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		drv, err := s.engine.Backends().Registry().Build(existing.DriverType, merged)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		_ = drv.Close()
		encCfg, err := s.cipher.EncryptSecret(merged)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		existing.EncryptedConfig = encCfg
	}

	if err := s.store.UpdateBackend(r.Context(), existing); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.engine.Backends().Invalidate(existing.ID)
	_ = s.store.AppendAuditLog(r.Context(), currentUser(r.Context()).Username, "BACKEND_UPDATE", existing.Name, "")
	writeJSON(w, http.StatusOK, s.toBackendView(*existing))
}

func (s *Server) handleDeleteBackend(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.store.DeleteBackend(r.Context(), id); err != nil {
		if errors.Is(err, meta.ErrNotFound) {
			writeError(w, http.StatusNotFound, "backend not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.engine.Backends().Invalidate(id)
	_ = s.store.AppendAuditLog(r.Context(), currentUser(r.Context()).Username, "BACKEND_DELETE", id, "")
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (s *Server) handleTestBackend(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.engine.Backends().TestBackend(r.Context(), id); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":    false,
			"error": err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
	})
}
