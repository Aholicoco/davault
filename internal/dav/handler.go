package dav

import (
	"net/http"
	"strings"

	"github.com/davault/davault/internal/config"
	"github.com/davault/davault/internal/engine"
	"github.com/davault/davault/internal/meta"
	"github.com/davault/davault/internal/vfs"
	"golang.org/x/net/webdav"
)

// Handler serves RFC 4918 WebDAV requests with Basic Auth and per-user VFS isolation.
type Handler struct {
	cfg    *config.Config
	store  *meta.Store
	engine *engine.Engine
	locks  webdav.LockSystem
}

func NewHandler(cfg *config.Config, store *meta.Store, eng *engine.Engine) *Handler {
	return &Handler{
		cfg:    cfg,
		store:  store,
		engine: eng,
		locks:  webdav.NewMemLS(),
	}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	username, password, ok := r.BasicAuth()
	if !ok {
		w.Header().Set("WWW-Authenticate", `Basic realm="DaVault WebDAV"`)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	user, err := h.store.AuthenticateUser(r.Context(), username, password)
	if err != nil {
		w.Header().Set("WWW-Authenticate", `Basic realm="DaVault WebDAV"`)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	prefix := strings.TrimRight(h.cfg.Server.WebDAVPrefix, "/")
	fs := vfs.New(h.store, h.engine, h.cfg.Storage.LocalDir, h.cfg.Storage.TempDir, user.WebDAVRoot, user.Username, user.CanWrite)
	wh := &webdav.Handler{
		Prefix:     prefix,
		FileSystem: fs,
		LockSystem: h.locks,
	}
	wh.ServeHTTP(w, r)
}
