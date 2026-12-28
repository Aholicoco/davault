package api

import (
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"

	"github.com/davault/davault/internal/config"
	"github.com/davault/davault/internal/crypto"
	"github.com/davault/davault/internal/dav"
	"github.com/davault/davault/internal/engine"
	"github.com/davault/davault/internal/meta"
)

// Server wires together WebDAV, REST management API, health probe, and embedded Web console.
type Server struct {
	cfg           *config.Config
	store         *meta.Store
	cipher        *crypto.Cipher
	engine        *engine.Engine
	davHandler    *dav.Handler
	sessionSecret []byte
	webFS         fs.FS
	log           *slog.Logger
	mux           *http.ServeMux
}

func NewServer(cfg *config.Config, store *meta.Store, cipher *crypto.Cipher, eng *engine.Engine, sessionSecret []byte, webFS fs.FS, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		cfg:           cfg,
		store:         store,
		cipher:        cipher,
		engine:        eng,
		davHandler:    dav.NewHandler(cfg, store, eng),
		sessionSecret: sessionSecret,
		webFS:         webFS,
		log:           logger,
		mux:           http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	})
	s.mux.HandleFunc("GET /metrics", s.handleMetrics)

	// WebDAV mount
	prefix := strings.TrimRight(s.cfg.Server.WebDAVPrefix, "/")
	s.mux.Handle(prefix, s.davHandler)
	s.mux.Handle(prefix+"/", s.davHandler)

	// Auth
	s.mux.HandleFunc("POST /api/v1/auth/login", s.handleLogin)
	s.mux.HandleFunc("GET /api/v1/auth/me", s.requireAuth(s.handleMe))

	// Dashboard & Files
	s.mux.HandleFunc("GET /api/v1/dashboard", s.requireAuth(s.handleDashboard))
	s.mux.HandleFunc("GET /api/v1/files", s.requireAuth(s.handleListFiles))
	s.mux.HandleFunc("POST /api/v1/files/upload", s.requireAuth(s.handleUploadFile))
	s.mux.HandleFunc("POST /api/v1/files/mkdir", s.requireAuth(s.handleMkdir))
	s.mux.HandleFunc("DELETE /api/v1/files/{id}", s.requireAuth(s.handleDeleteFile))
	s.mux.HandleFunc("GET /api/v1/files/{id}/versions", s.requireAuth(s.handleListVersions))
	s.mux.HandleFunc("GET /api/v1/files/{id}/download", s.requireAuth(s.handleDownloadFile))
	s.mux.HandleFunc("POST /api/v1/files/{id}/restore", s.requireAuth(s.handleRestoreFile))
	s.mux.HandleFunc("POST /api/v1/files/{id}/evict", s.requireAuth(s.handleEvictFile))
	s.mux.HandleFunc("POST /api/v1/files/{id}/pin", s.requireAuth(s.handlePinFile))
	s.mux.HandleFunc("POST /api/v1/backup/flush", s.requireAuth(s.handleFlushBackup))

	// Backends
	s.mux.HandleFunc("GET /api/v1/backends", s.requireAuth(s.handleListBackends))
	s.mux.HandleFunc("POST /api/v1/backends", s.requireAuth(s.handleCreateBackend))
	s.mux.HandleFunc("PUT /api/v1/backends/{id}", s.requireAuth(s.handleUpdateBackend))
	s.mux.HandleFunc("DELETE /api/v1/backends/{id}", s.requireAuth(s.handleDeleteBackend))
	s.mux.HandleFunc("POST /api/v1/backends/{id}/test", s.requireAuth(s.handleTestBackend))

	// Jobs & Audit
	s.mux.HandleFunc("GET /api/v1/jobs", s.requireAuth(s.handleListJobs))
	s.mux.HandleFunc("POST /api/v1/jobs/{id}/retry", s.requireAuth(s.handleRetryJob))
	s.mux.HandleFunc("GET /api/v1/audit", s.requireAuth(s.handleListAudit))

	// Routing Rules
	s.mux.HandleFunc("GET /api/v1/rules", s.requireAuth(s.handleListRules))
	s.mux.HandleFunc("POST /api/v1/rules", s.requireAuth(s.handleCreateRule))
	s.mux.HandleFunc("PUT /api/v1/rules/{id}", s.requireAuth(s.handleUpdateRule))
	s.mux.HandleFunc("DELETE /api/v1/rules/{id}", s.requireAuth(s.handleDeleteRule))

	// Manifest & Bare-Metal Recovery
	s.mux.HandleFunc("GET /api/v1/manifest/status", s.requireAuth(s.handleManifestStatus))
	s.mux.HandleFunc("POST /api/v1/manifest/backup", s.requireAuth(s.handleManifestBackup))
	s.mux.HandleFunc("POST /api/v1/recovery/preview", s.requireAuth(s.handleRecoveryPreview))
	s.mux.HandleFunc("POST /api/v1/recovery/apply", s.requireAuth(s.handleRecoveryApply))

	// Alerts
	s.mux.HandleFunc("GET /api/v1/settings/alerts", s.requireAuth(s.handleGetAlerts))
	s.mux.HandleFunc("PUT /api/v1/settings/alerts", s.requireAuth(s.handleSaveAlerts))
	s.mux.HandleFunc("POST /api/v1/settings/alerts/test", s.requireAuth(s.handleTestAlerts))

	// OAuth2 Helpers
	s.mux.HandleFunc("POST /api/v1/oauth/onedrive/url", s.requireAuth(s.handleOneDriveAuthURL))
	s.mux.HandleFunc("POST /api/v1/oauth/onedrive/exchange", s.requireAuth(s.handleOneDriveExchange))
	s.mux.HandleFunc("POST /api/v1/oauth/gdrive/url", s.requireAuth(s.handleGDriveAuthURL))
	s.mux.HandleFunc("POST /api/v1/oauth/gdrive/exchange", s.requireAuth(s.handleGDriveExchange))

	// M3 Maintenance, Scrubbing & Trash
	s.mux.HandleFunc("GET /api/v1/ops/status", s.requireAuth(s.handleOpsStatus))
	s.mux.HandleFunc("PUT /api/v1/ops/policy", s.requireAuth(s.handleSaveOpsPolicy))
	s.mux.HandleFunc("POST /api/v1/ops/evict", s.requireAuth(s.handleRunAutoEvict))
	s.mux.HandleFunc("POST /api/v1/ops/gc", s.requireAuth(s.handleRunGC))
	s.mux.HandleFunc("POST /api/v1/ops/verify", s.requireAuth(s.handleRunVerify))
	s.mux.HandleFunc("GET /api/v1/trash", s.requireAuth(s.handleListTrash))
	s.mux.HandleFunc("POST /api/v1/trash/{id}/restore", s.requireAuth(s.handleRestoreTrash))

	// Embedded Web UI
	if s.webFS != nil {
		fileServer := http.FileServer(http.FS(s.webFS))
		s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == prefix || strings.HasPrefix(r.URL.Path, prefix+"/") {
				http.NotFound(w, r)
				return
			}
			fileServer.ServeHTTP(w, r)
		})
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}
