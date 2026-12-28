package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/davault/davault/internal/engine"
	"github.com/davault/davault/internal/meta"
	"github.com/davault/davault/internal/notify"
	"github.com/davault/davault/internal/storage"
)

// --- Routing Rules ---

func (s *Server) handleListRules(w http.ResponseWriter, r *http.Request) {
	rules, err := s.store.ListRoutingRules(r.Context(), false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if rules == nil {
		rules = []meta.RoutingRule{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"rules": rules})
}

func (s *Server) handleCreateRule(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name        string   `json:"name"`
		PathPattern string   `json:"path_pattern"`
		MinSize     int64    `json:"min_size"`
		MaxSize     int64    `json:"max_size"`
		BackendIDs  []string `json:"backend_ids"`
		Priority    int      `json:"priority"`
		StopOnMatch *bool    `json:"stop_on_match"`
		Enabled     *bool    `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	stop := true
	if req.StopOnMatch != nil {
		stop = *req.StopOnMatch
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	rule := &meta.RoutingRule{
		Name:        strings.TrimSpace(req.Name),
		PathPattern: strings.TrimSpace(req.PathPattern),
		MinSize:     req.MinSize,
		MaxSize:     req.MaxSize,
		BackendIDs:  req.BackendIDs,
		Priority:    req.Priority,
		StopOnMatch: stop,
		Enabled:     enabled,
	}
	if err := s.store.CreateRoutingRule(r.Context(), rule); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	_ = s.store.AppendAuditLog(r.Context(), currentUser(r.Context()).Username, "RULE_CREATE", rule.PathPattern, rule.Name)
	writeJSON(w, http.StatusCreated, rule)
}

func (s *Server) handleUpdateRule(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	existing, err := s.store.GetRoutingRuleByID(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, "rule not found")
		return
	}
	var req struct {
		Name        *string  `json:"name"`
		PathPattern *string  `json:"path_pattern"`
		MinSize     *int64   `json:"min_size"`
		MaxSize     *int64   `json:"max_size"`
		BackendIDs  []string `json:"backend_ids"`
		Priority    *int     `json:"priority"`
		StopOnMatch *bool    `json:"stop_on_match"`
		Enabled     *bool    `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Name != nil && strings.TrimSpace(*req.Name) != "" {
		existing.Name = strings.TrimSpace(*req.Name)
	}
	if req.PathPattern != nil && strings.TrimSpace(*req.PathPattern) != "" {
		existing.PathPattern = strings.TrimSpace(*req.PathPattern)
	}
	if req.MinSize != nil {
		existing.MinSize = *req.MinSize
	}
	if req.MaxSize != nil {
		existing.MaxSize = *req.MaxSize
	}
	if req.BackendIDs != nil {
		existing.BackendIDs = req.BackendIDs
	}
	if req.Priority != nil {
		existing.Priority = *req.Priority
	}
	if req.StopOnMatch != nil {
		existing.StopOnMatch = *req.StopOnMatch
	}
	if req.Enabled != nil {
		existing.Enabled = *req.Enabled
	}
	if err := s.store.UpdateRoutingRule(r.Context(), existing); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = s.store.AppendAuditLog(r.Context(), currentUser(r.Context()).Username, "RULE_UPDATE", existing.PathPattern, existing.Name)
	writeJSON(w, http.StatusOK, existing)
}

func (s *Server) handleDeleteRule(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.store.DeleteRoutingRule(r.Context(), id); err != nil {
		if errors.Is(err, meta.ErrNotFound) {
			writeError(w, http.StatusNotFound, "rule not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = s.store.AppendAuditLog(r.Context(), currentUser(r.Context()).Username, "RULE_DELETE", id, "")
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

// --- Manifest Backup & Bare-Metal Recovery ---

func (s *Server) handleManifestStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.engine.GetManifestStatus(r.Context()))
}

func (s *Server) handleManifestBackup(w http.ResponseWriter, r *http.Request) {
	res, err := s.engine.BackupManifestNow(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleRecoveryPreview(w http.ResponseWriter, r *http.Request) {
	var req engine.RecoveryRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	preview, err := s.engine.PreviewRemoteManifest(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

func (s *Server) handleRecoveryApply(w http.ResponseWriter, r *http.Request) {
	var req engine.RecoveryRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	res, err := s.engine.ApplyRemoteManifest(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// --- Alerts ---

func (s *Server) handleGetAlerts(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.engine.Notifier().GetConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, cfg.Masked())
}

func (s *Server) handleSaveAlerts(w http.ResponseWriter, r *http.Request) {
	var cfg notify.AlertConfig
	if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	saved, err := s.engine.Notifier().SaveConfig(r.Context(), cfg)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = s.store.AppendAuditLog(r.Context(), currentUser(r.Context()).Username, "ALERTS_UPDATE", "", fmt.Sprintf("enabled=%v", saved.Enabled))
	writeJSON(w, http.StatusOK, saved.Masked())
}

func (s *Server) handleTestAlerts(w http.ResponseWriter, r *http.Request) {
	var cfg notify.AlertConfig
	if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := s.engine.Notifier().Test(r.Context(), cfg); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- OAuth2 Helpers ---

func (s *Server) handleOneDriveAuthURL(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ClientID    string `json:"client_id"`
		TenantID    string `json:"tenant_id"`
		RedirectURI string `json:"redirect_uri"`
		AuthBaseURL string `json:"auth_base_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.ClientID) == "" || strings.TrimSpace(req.RedirectURI) == "" {
		writeError(w, http.StatusBadRequest, "client_id and redirect_uri are required")
		return
	}
	u := storage.OneDriveAuthURL(strings.TrimSpace(req.ClientID), strings.TrimSpace(req.TenantID), strings.TrimSpace(req.RedirectURI), strings.TrimSpace(req.AuthBaseURL))
	writeJSON(w, http.StatusOK, map[string]any{"url": u})
}

func (s *Server) handleOneDriveExchange(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		TenantID     string `json:"tenant_id"`
		RedirectURI  string `json:"redirect_uri"`
		Code         string `json:"code"`
		AuthBaseURL  string `json:"auth_base_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.ClientID) == "" || strings.TrimSpace(req.Code) == "" || strings.TrimSpace(req.RedirectURI) == "" {
		writeError(w, http.StatusBadRequest, "client_id, redirect_uri, and code are required")
		return
	}
	rt, err := storage.ExchangeOneDriveCode(r.Context(), req.ClientID, req.ClientSecret, req.TenantID, req.RedirectURI, req.Code, req.AuthBaseURL)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"refresh_token": rt})
}

func (s *Server) handleGDriveAuthURL(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ClientID    string `json:"client_id"`
		RedirectURI string `json:"redirect_uri"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.ClientID) == "" || strings.TrimSpace(req.RedirectURI) == "" {
		writeError(w, http.StatusBadRequest, "client_id and redirect_uri are required")
		return
	}
	u := storage.GDriveAuthURL(strings.TrimSpace(req.ClientID), strings.TrimSpace(req.RedirectURI))
	writeJSON(w, http.StatusOK, map[string]any{"url": u})
}

func (s *Server) handleGDriveExchange(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		RedirectURI  string `json:"redirect_uri"`
		Code         string `json:"code"`
		TokenURL     string `json:"token_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.ClientID) == "" || strings.TrimSpace(req.Code) == "" || strings.TrimSpace(req.RedirectURI) == "" {
		writeError(w, http.StatusBadRequest, "client_id, redirect_uri, and code are required")
		return
	}
	rt, err := storage.ExchangeGDriveCode(r.Context(), req.ClientID, req.ClientSecret, req.RedirectURI, req.Code, req.TokenURL)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"refresh_token": rt})
}
