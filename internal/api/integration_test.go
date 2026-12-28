package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/davault/davault/internal/config"
	"github.com/davault/davault/internal/crypto"
	"github.com/davault/davault/internal/engine"
	"github.com/davault/davault/internal/meta"
	"github.com/davault/davault/internal/storage"
	"github.com/davault/davault/web"
	"golang.org/x/net/webdav"
)

func TestFullEndToEndWorkflow(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	// Spin up an in-process remote WebDAV target.
	remoteDAV := &webdav.Handler{
		FileSystem: webdav.NewMemFS(),
		LockSystem: webdav.NewMemLS(),
	}
	remoteDAVSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "davuser" || p != "davpass" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		remoteDAV.ServeHTTP(w, r)
	}))
	defer remoteDAVSrv.Close()

	// Secondary localfs backup target.
	localBackupDir := filepath.Join(dir, "localfs_backup")

	// Configure DaVault server.
	cfg := config.Default()
	cfg.Storage.DataDir = dir
	cfg.Storage.LocalDir = filepath.Join(dir, "files")
	cfg.Storage.TempDir = filepath.Join(dir, "tmp")
	cfg.Storage.DBPath = filepath.Join(dir, "davault.db")
	cfg.Backup.SmallFileThreshold = 64 * 1024
	cfg.Backup.ChunkSize = 32 * 1024
	_ = os.MkdirAll(cfg.Storage.LocalDir, 0o755)

	store, err := meta.Open(cfg.Storage.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.EnsureAdminUser(ctx, "admin", "secret123"); err != nil {
		t.Fatal(err)
	}
	c, err := crypto.NewCipher("e2e-master-password", nil)
	if err != nil {
		t.Fatal(err)
	}
	eng := engine.New(cfg, store, c, storage.NewDefaultRegistry(), nil)
	defer eng.Stop()

	uiFS, err := web.StaticFS()
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(cfg, store, c, eng, []byte("0123456789abcdef0123456789abcdef"), uiFS, nil)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	client := ts.Client()
	doDAV := func(method, p string, body []byte) *http.Response {
		req, err := http.NewRequest(method, ts.URL+"/dav"+p, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth("admin", "secret123")
		if method == "PROPFIND" {
			req.Header.Set("Depth", "1")
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// 1. Verify Web UI is served.
	uiResp, err := client.Get(ts.URL + "/")
	if err != nil || uiResp.StatusCode != http.StatusOK {
		t.Fatalf("GET / failed: resp=%v err=%v", uiResp, err)
	}
	uiHTML, _ := io.ReadAll(uiResp.Body)
	uiResp.Body.Close()
	if !strings.Contains(string(uiHTML), "DaVault") {
		t.Fatalf("embedded UI HTML missing DaVault title")
	}

	// 2. Login via REST API.
	loginBody, _ := json.Marshal(map[string]string{"username": "admin", "password": "secret123"})
	resp, err := client.Post(ts.URL+"/api/v1/auth/login", "application/json", bytes.NewReader(loginBody))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("login failed: resp=%v err=%v", resp, err)
	}
	var loginRes struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&loginRes)
	resp.Body.Close()
	if loginRes.Token == "" {
		t.Fatalf("empty token")
	}

	doAPI := func(method, p string, body any) (int, []byte) {
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, ts.URL+p, r)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+loginRes.Token)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, out
	}

	// 3. Register both remote WebDAV and localfs backends and test connectivity.
	code, out := doAPI("POST", "/api/v1/backends", map[string]any{
		"name":        "remote-dav",
		"driver_type": "webdav",
		"layout":      "PACK_ENC",
		"priority":    10,
		"config": map[string]any{
			"url":      remoteDAVSrv.URL,
			"username": "davuser",
			"password": "davpass",
			"prefix":   "davault",
		},
	})
	if code != http.StatusCreated {
		t.Fatalf("create webdav backend failed: %d %s", code, out)
	}
	var be1 struct{ ID string }
	_ = json.Unmarshal(out, &be1)

	code, out = doAPI("POST", "/api/v1/backends/"+be1.ID+"/test", nil)
	if code != http.StatusOK || !strings.Contains(string(out), `"ok":true`) {
		t.Fatalf("test webdav backend failed: %d %s", code, out)
	}

	code, out = doAPI("POST", "/api/v1/backends", map[string]any{
		"name":        "local-bak",
		"driver_type": "localfs",
		"layout":      "PACK_ENC",
		"priority":    20,
		"config":      map[string]any{"root_dir": localBackupDir},
	})
	if code != http.StatusCreated {
		t.Fatalf("create localfs backend failed: %d %s", code, out)
	}

	// 4. WebDAV MKCOL + PUT small notes + 1 large file.
	r := doDAV("MKCOL", "/notes", nil)
	r.Body.Close()
	if r.StatusCode != http.StatusCreated {
		t.Fatalf("MKCOL /notes status=%d", r.StatusCode)
	}
	noteV1 := []byte("Version 1 of my important Obsidian note.")
	r = doDAV("PUT", "/notes/plan.md", noteV1)
	r.Body.Close()
	if r.StatusCode != http.StatusCreated && r.StatusCode != http.StatusNoContent {
		t.Fatalf("PUT note status=%d", r.StatusCode)
	}
	r = doDAV("PUT", "/notes/extra.md", []byte("Second note in the same pack."))
	r.Body.Close()

	large := make([]byte, 100*1024)
	_, _ = rand.Read(large)
	r = doDAV("PUT", "/notes/big.bin", large)
	r.Body.Close()
	if r.StatusCode != http.StatusCreated && r.StatusCode != http.StatusNoContent {
		t.Fatalf("PUT big.bin status=%d", r.StatusCode)
	}

	// 5. Flush backup and verify both backends SYNCED.
	code, out = doAPI("POST", "/api/v1/backup/flush", nil)
	if code != http.StatusOK {
		t.Fatalf("flush failed: %d %s", code, out)
	}

	code, out = doAPI("GET", "/api/v1/files?path=/notes", nil)
	if code != http.StatusOK {
		t.Fatalf("list files failed: %d %s", code, out)
	}
	var listRes struct {
		Entries []meta.NodeEntry `json:"entries"`
	}
	_ = json.Unmarshal(out, &listRes)
	var planEntry *meta.NodeEntry
	var bigEntry *meta.NodeEntry
	for i := range listRes.Entries {
		if listRes.Entries[i].Name == "plan.md" {
			planEntry = &listRes.Entries[i]
		}
		if listRes.Entries[i].Name == "big.bin" {
			bigEntry = &listRes.Entries[i]
		}
	}
	if planEntry == nil || planEntry.SyncedCount != 2 {
		t.Fatalf("expected plan.md synced on 2 backends, got %+v", planEntry)
	}
	if bigEntry == nil || bigEntry.SyncedCount != 2 {
		t.Fatalf("expected big.bin synced on 2 backends, got %+v", bigEntry)
	}

	// 6. Evict plan.md, confirm removed from local disk, PROPFIND shows real size, GET recalls transparently.
	code, out = doAPI("POST", "/api/v1/files/"+planEntry.ID+"/evict", nil)
	if code != http.StatusOK {
		t.Fatalf("evict failed: %d %s", code, out)
	}
	if _, err := os.Stat(filepath.Join(cfg.Storage.LocalDir, "notes/plan.md")); !os.IsNotExist(err) {
		t.Fatalf("expected evicted plan.md removed from disk")
	}

	propResp := doDAV("PROPFIND", "/notes/plan.md", nil)
	propBody, _ := io.ReadAll(propResp.Body)
	propResp.Body.Close()
	if propResp.StatusCode != http.StatusMultiStatus || !strings.Contains(string(propBody), fmt.Sprintf(">%d<", len(noteV1))) {
		t.Fatalf("PROPFIND on COLD file unexpected: status=%d body=%s", propResp.StatusCode, propBody)
	}

	getResp := doDAV("GET", "/notes/plan.md", nil)
	gotV1, _ := io.ReadAll(getResp.Body)
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK || !bytes.Equal(gotV1, noteV1) {
		t.Fatalf("transparent WebDAV GET recall failed: status=%d got=%q", getResp.StatusCode, gotV1)
	}

	// 7. Overwrite plan.md with v2, then restore v1 via API and verify WebDAV GET returns v1!
	noteV2 := []byte("Version 2 overwritten content!")
	r = doDAV("PUT", "/notes/plan.md", noteV2)
	r.Body.Close()
	if r.StatusCode != http.StatusCreated && r.StatusCode != http.StatusNoContent {
		t.Fatalf("PUT v2 status=%d", r.StatusCode)
	}

	code, out = doAPI("POST", "/api/v1/files/"+planEntry.ID+"/restore", map[string]string{
		"version_id": planEntry.CurrentVersionID,
		"mode":       "overwrite",
	})
	if code != http.StatusOK {
		t.Fatalf("restore v1 failed: %d %s", code, out)
	}

	getRestored := doDAV("GET", "/notes/plan.md", nil)
	gotRestored, _ := io.ReadAll(getRestored.Body)
	getRestored.Body.Close()
	if getRestored.StatusCode != http.StatusOK || !bytes.Equal(gotRestored, noteV1) {
		t.Fatalf("expected restored v1 %q, got %q", noteV1, gotRestored)
	}

	// 8. Also check evicted big.bin recalls via Range GET!
	code, out = doAPI("POST", "/api/v1/files/"+bigEntry.ID+"/evict", nil)
	if code != http.StatusOK {
		t.Fatalf("evict big.bin failed: %d %s", code, out)
	}
	rangeReq, _ := http.NewRequest("GET", ts.URL+"/dav/notes/big.bin", nil)
	rangeReq.SetBasicAuth("admin", "secret123")
	rangeReq.Header.Set("Range", "bytes=100-199")
	rangeResp, err := client.Do(rangeReq)
	if err != nil {
		t.Fatal(err)
	}
	slice, _ := io.ReadAll(rangeResp.Body)
	rangeResp.Body.Close()
	if rangeResp.StatusCode != http.StatusPartialContent || !bytes.Equal(slice, large[100:200]) {
		t.Fatalf("Range GET after cold recall failed: status=%d len=%d", rangeResp.StatusCode, len(slice))
	}
}

func TestM2RoutingRecoveryAndAlertsE2E(t *testing.T) {
	ctx := context.Background()
	sharedBackupDir := filepath.Join(t.TempDir(), "shared_localfs")

	newTestServer := func(masterKey string) (*httptest.Server, *config.Config, *meta.Store, *engine.Engine, string) {
		dir := t.TempDir()
		cfg := config.Default()
		cfg.Storage.DataDir = dir
		cfg.Storage.LocalDir = filepath.Join(dir, "files")
		cfg.Storage.TempDir = filepath.Join(dir, "tmp")
		cfg.Storage.DBPath = filepath.Join(dir, "davault.db")
		_ = os.MkdirAll(cfg.Storage.LocalDir, 0o755)
		store, err := meta.Open(cfg.Storage.DBPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.EnsureAdminUser(ctx, "admin", "secret123"); err != nil {
			t.Fatal(err)
		}
		c, err := crypto.NewCipher(masterKey, nil)
		if err != nil {
			t.Fatal(err)
		}
		eng := engine.New(cfg, store, c, storage.NewDefaultRegistry(), nil)
		uiFS, _ := web.StaticFS()
		srv := NewServer(cfg, store, c, eng, []byte("0123456789abcdef0123456789abcdef"), uiFS, nil)
		ts := httptest.NewServer(srv)
		t.Cleanup(func() {
			ts.Close()
			eng.Stop()
			store.Close()
		})

		loginBody, _ := json.Marshal(map[string]string{"username": "admin", "password": "secret123"})
		resp, err := ts.Client().Post(ts.URL+"/api/v1/auth/login", "application/json", bytes.NewReader(loginBody))
		if err != nil {
			t.Fatal(err)
		}
		var lr struct{ Token string }
		_ = json.NewDecoder(resp.Body).Decode(&lr)
		resp.Body.Close()
		return ts, cfg, store, eng, lr.Token
	}

	doAPI := func(ts *httptest.Server, tok, method, p string, body any) (int, []byte) {
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, ts.URL+p, r)
		req.Header.Set("Authorization", "Bearer "+tok)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, out
	}

	// Instance 1
	ts1, _, _, _, tok1 := newTestServer("orig-m2-master-key")
	code, out := doAPI(ts1, tok1, "GET", "/api/v1/backends", nil)
	if code != http.StatusOK || !strings.Contains(string(out), `"telegram"`) || !strings.Contains(string(out), `"onedrive"`) || !strings.Contains(string(out), `"gdrive"`) {
		t.Fatalf("expected all 6 supported drivers, got %d %s", code, out)
	}

	code, out = doAPI(ts1, tok1, "POST", "/api/v1/backends", map[string]any{
		"name":        "main-bak",
		"driver_type": "localfs",
		"layout":      "PACK_ENC",
		"priority":    10,
		"config":      map[string]any{"root_dir": sharedBackupDir},
	})
	if code != http.StatusCreated {
		t.Fatalf("create backend failed: %d %s", code, out)
	}
	var be struct{ ID string }
	_ = json.Unmarshal(out, &be)

	// Routing rule API
	code, out = doAPI(ts1, tok1, "POST", "/api/v1/rules", map[string]any{
		"name":         "notes-rule",
		"path_pattern": "/notes/**",
		"backend_ids":  []string{be.ID},
		"priority":     10,
	})
	if code != http.StatusCreated {
		t.Fatalf("create rule failed: %d %s", code, out)
	}

	// Alerts API roundtrip & masking
	webhookHit := false
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		webhookHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer hookSrv.Close()

	code, out = doAPI(ts1, tok1, "PUT", "/api/v1/settings/alerts", map[string]any{
		"enabled":            true,
		"webhook_url":        hookSrv.URL,
		"telegram_bot_token": "999:SECRET",
		"telegram_chat_id":   "123",
	})
	if code != http.StatusOK || strings.Contains(string(out), "SECRET") {
		t.Fatalf("expected saved alerts masked, got %d %s", code, out)
	}
	code, out = doAPI(ts1, tok1, "POST", "/api/v1/settings/alerts/test", map[string]any{
		"webhook_url": hookSrv.URL,
	})
	if code != http.StatusOK || !webhookHit {
		t.Fatalf("alert test failed: %d %s hit=%v", code, out, webhookHit)
	}

	// Upload via WebDAV & flush (triggers manifest backup automatically)
	putContent := []byte("Important note recovered bare-metal over WebDAV!")
	req, _ := http.NewRequest("PUT", ts1.URL+"/dav/notes/dr.md", bytes.NewReader(putContent))
	req.SetBasicAuth("admin", "secret123")
	resp, err := ts1.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	code, out = doAPI(ts1, tok1, "POST", "/api/v1/backup/flush", nil)
	if code != http.StatusOK {
		t.Fatalf("flush failed: %d %s", code, out)
	}
	code, out = doAPI(ts1, tok1, "GET", "/api/v1/manifest/status", nil)
	if code != http.StatusOK || !strings.Contains(string(out), `"backend_count":1`) {
		t.Fatalf("expected manifest status backend_count=1, got %d %s", code, out)
	}

	// Instance 2: totally fresh server with different initial master password!
	ts2, _, _, _, tok2 := newTestServer("brand-new-temp-key")
	recPayload := map[string]any{
		"driver_type":     "localfs",
		"name":            "recovered-localfs",
		"master_password": "orig-m2-master-key",
		"config":          map[string]any{"root_dir": sharedBackupDir},
	}
	code, out = doAPI(ts2, tok2, "POST", "/api/v1/recovery/preview", recPayload)
	if code != http.StatusOK || !strings.Contains(string(out), `"/notes/dr.md"`) {
		t.Fatalf("recovery preview failed: %d %s", code, out)
	}
	code, out = doAPI(ts2, tok2, "POST", "/api/v1/recovery/apply", recPayload)
	if code != http.StatusOK {
		t.Fatalf("recovery apply failed: %d %s", code, out)
	}

	// WebDAV GET on fresh Instance 2 transparently recalls recovered cold file!
	gReq, _ := http.NewRequest("GET", ts2.URL+"/dav/notes/dr.md", nil)
	gReq.SetBasicAuth("admin", "secret123")
	gResp, err := ts2.Client().Do(gReq)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(gResp.Body)
	gResp.Body.Close()
	if gResp.StatusCode != http.StatusOK || !bytes.Equal(got, putContent) {
		t.Fatalf("recovered WebDAV GET failed: status=%d got=%q", gResp.StatusCode, got)
	}
}

func TestM3OpsTrashAndMetricsE2E(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Storage.DataDir = dir
	cfg.Storage.LocalDir = filepath.Join(dir, "files")
	cfg.Storage.TempDir = filepath.Join(dir, "tmp")
	cfg.Storage.DBPath = filepath.Join(dir, "davault.db")
	_ = os.MkdirAll(cfg.Storage.LocalDir, 0o755)

	store, err := meta.Open(cfg.Storage.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.EnsureAdminUser(ctx, "admin", "secret123"); err != nil {
		t.Fatal(err)
	}
	c, err := crypto.NewCipher("m3-e2e-master-key", nil)
	if err != nil {
		t.Fatal(err)
	}
	eng := engine.New(cfg, store, c, storage.NewDefaultRegistry(), nil)
	defer eng.Stop()

	uiFS, _ := web.StaticFS()
	srv := NewServer(cfg, store, c, eng, []byte("0123456789abcdef0123456789abcdef"), uiFS, nil)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	loginBody, _ := json.Marshal(map[string]string{"username": "admin", "password": "secret123"})
	resp, err := ts.Client().Post(ts.URL+"/api/v1/auth/login", "application/json", bytes.NewReader(loginBody))
	if err != nil {
		t.Fatal(err)
	}
	var lr struct{ Token string }
	_ = json.NewDecoder(resp.Body).Decode(&lr)
	resp.Body.Close()

	doAPI := func(method, p string, body any) (int, []byte) {
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, ts.URL+p, r)
		req.Header.Set("Authorization", "Bearer "+lr.Token)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, out
	}

	// Register localfs backend
	code, out := doAPI("POST", "/api/v1/backends", map[string]any{
		"name":        "m3-bak",
		"driver_type": "localfs",
		"layout":      "PACK_ENC",
		"priority":    10,
		"config":      map[string]any{"root_dir": filepath.Join(dir, "remote")},
	})
	if code != http.StatusCreated {
		t.Fatalf("create backend: %d %s", code, out)
	}

	// Upload a file via WebDAV and flush backup
	body := []byte("Soft-deleted file rescued from M3 Trash and recalled over WebDAV!")
	putReq, _ := http.NewRequest("PUT", ts.URL+"/dav/rescue.txt", bytes.NewReader(body))
	putReq.SetBasicAuth("admin", "secret123")
	pr, err := ts.Client().Do(putReq)
	if err != nil {
		t.Fatal(err)
	}
	pr.Body.Close()

	code, _ = doAPI("POST", "/api/v1/backup/flush", nil)
	if code != http.StatusOK {
		t.Fatalf("flush failed: %d", code)
	}

	// Delete file via WebDAV -> enters Trash!
	delReq, _ := http.NewRequest("DELETE", ts.URL+"/dav/rescue.txt", nil)
	delReq.SetBasicAuth("admin", "secret123")
	dr, err := ts.Client().Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	dr.Body.Close()

	// List trash and restore it!
	code, out = doAPI("GET", "/api/v1/trash", nil)
	if code != http.StatusOK {
		t.Fatalf("list trash: %d %s", code, out)
	}
	var trashRes struct {
		Items []meta.TrashEntry `json:"items"`
	}
	_ = json.Unmarshal(out, &trashRes)
	if len(trashRes.Items) != 1 || trashRes.Items[0].OriginalPath != "/rescue.txt" {
		t.Fatalf("unexpected trash items: %+v", trashRes.Items)
	}
	code, out = doAPI("POST", "/api/v1/trash/"+trashRes.Items[0].ID+"/restore", nil)
	if code != http.StatusOK {
		t.Fatalf("restore trash: %d %s", code, out)
	}

	// WebDAV GET transparently recalls the rescued file from remote backup!
	getReq, _ := http.NewRequest("GET", ts.URL+"/dav/rescue.txt", nil)
	getReq.SetBasicAuth("admin", "secret123")
	gr, err := ts.Client().Do(getReq)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(gr.Body)
	gr.Body.Close()
	if gr.StatusCode != http.StatusOK || !bytes.Equal(got, body) {
		t.Fatalf("GET rescued file failed: status=%d got=%q", gr.StatusCode, got)
	}

	// Update maintenance policy + trigger verify + GC + check /metrics
	code, out = doAPI("PUT", "/api/v1/ops/policy", map[string]any{
		"auto_evict_enabled":      true,
		"max_local_bytes":         10 * 1024 * 1024,
		"disk_high_watermark_pct": 85,
		"disk_low_watermark_pct":  65,
		"gc_enabled":              true,
		"trash_retention_days":    15,
		"keep_last_versions":      3,
		"compact_dead_ratio":      0.5,
		"verify_enabled":          true,
		"verify_full_decrypt":     true,
		"verify_auto_heal":        true,
	})
	if code != http.StatusOK {
		t.Fatalf("save ops policy: %d %s", code, out)
	}
	code, out = doAPI("POST", "/api/v1/ops/verify", map[string]any{"full_decrypt": true})
	if code != http.StatusOK || !strings.Contains(string(out), `"corrupted":0`) {
		t.Fatalf("verify failed: %d %s", code, out)
	}
	code, out = doAPI("POST", "/api/v1/ops/gc", nil)
	if code != http.StatusOK {
		t.Fatalf("gc failed: %d %s", code, out)
	}
	code, out = doAPI("GET", "/api/v1/ops/status", nil)
	if code != http.StatusOK || !strings.Contains(string(out), `"auto_evict_enabled":true`) {
		t.Fatalf("ops status unexpected: %d %s", code, out)
	}

	// Prometheus /metrics endpoint
	mResp, err := ts.Client().Get(ts.URL + "/metrics")
	if err != nil || mResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics failed: resp=%v err=%v", mResp, err)
	}
	mText, _ := io.ReadAll(mResp.Body)
	mResp.Body.Close()
	for _, want := range []string{"davault_files_total 1", "davault_recalls_total 1", "davault_verify_checked_total 1"} {
		if !strings.Contains(string(mText), want) {
			t.Fatalf("/metrics missing %q:\n%s", want, string(mText))
		}
	}
}


