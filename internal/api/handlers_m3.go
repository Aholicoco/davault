package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/davault/davault/internal/engine"
	"github.com/davault/davault/internal/meta"
)

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	text, err := s.engine.RenderPrometheusMetrics(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(text))
}

func (s *Server) handleOpsStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.engine.GetOpsStatus(r.Context()))
}

func (s *Server) handleSaveOpsPolicy(w http.ResponseWriter, r *http.Request) {
	var pol engine.MaintenancePolicy
	if err := json.NewDecoder(r.Body).Decode(&pol); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	saved, err := s.engine.SaveMaintenancePolicy(r.Context(), pol)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = s.store.AppendAuditLog(r.Context(), currentUser(r.Context()).Username, "OPS_POLICY_UPDATE", "", fmt.Sprintf("auto_evict=%v gc=%v verify=%v", saved.AutoEvictEnabled, saved.GCEnabled, saved.VerifyEnabled))
	writeJSON(w, http.StatusOK, saved)
}

func (s *Server) handleRunAutoEvict(w http.ResponseWriter, r *http.Request) {
	res, err := s.engine.RunAutoEvictNow(r.Context(), true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleRunGC(w http.ResponseWriter, r *http.Request) {
	res, err := s.engine.RunGCNow(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleRunVerify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		FullDecrypt *bool `json:"full_decrypt"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	full := s.engine.GetMaintenancePolicy(r.Context()).VerifyFullDecrypt
	if req.FullDecrypt != nil {
		full = *req.FullDecrypt
	}
	res, err := s.engine.RunVerifyNow(r.Context(), full)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListTrash(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListTrashNodes(r.Context(), 200)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if items == nil {
		items = []meta.TrashEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleRestoreTrash(w http.ResponseWriter, r *http.Request) {
	nodeID := r.PathValue("id")
	node, err := s.store.RestoreTrashNode(r.Context(), nodeID)
	if err != nil {
		if errors.Is(err, meta.ErrNotFound) {
			writeError(w, http.StatusNotFound, "trash item not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = s.store.AppendAuditLog(r.Context(), currentUser(r.Context()).Username, "TRASH_RESTORE", node.Path, "id="+node.ID)
	writeJSON(w, http.StatusOK, map[string]any{"node": node})
}
