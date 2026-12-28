package engine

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
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/davault/davault/internal/config"
	"github.com/davault/davault/internal/meta"
	"github.com/davault/davault/internal/storage"
)

func TestRoutingRulesSeparatePackfiles(t *testing.T) {
	ctx := context.Background()
	e, store, c, dir := setupTestEngine(t, nil)
	dirA := filepath.Join(dir, "beA")
	dirB := filepath.Join(dir, "beB")
	bA := addLocalFSBackend(t, store, c, "backend-A", dirA, 10)
	bB := addLocalFSBackend(t, store, c, "backend-B", dirB, 20)

	if err := store.CreateRoutingRule(ctx, &meta.RoutingRule{
		Name: "notes-only-A", PathPattern: "/notes/**", BackendIDs: []string{bA.ID}, Priority: 10, StopOnMatch: true, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateRoutingRule(ctx, &meta.RoutingRule{
		Name: "photos-only-B", PathPattern: "/photos/**", BackendIDs: []string{bB.ID}, Priority: 20, StopOnMatch: true, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	_, vNote := writeTrackedFile(t, e, store, "/notes/a.md", []byte("private note routed to A"))
	_, vPhoto := writeTrackedFile(t, e, store, "/photos/p.jpg", []byte("photo routed to B"))
	_, vMisc := writeTrackedFile(t, e, store, "/misc.txt", []byte("fallback routed to both A and B"))

	if _, err := e.FlushNow(ctx); err != nil {
		t.Fatalf("FlushNow: %v", err)
	}

	// /notes/a.md should ONLY be synced to backend-A
	rNote, _ := store.GetVersionReplicas(ctx, vNote.ID)
	if len(rNote) != 1 || rNote[0].BackendID != bA.ID || rNote[0].SyncState != meta.SyncSynced {
		t.Fatalf("expected note replica only on A, got %+v", rNote)
	}
	// /photos/p.jpg should ONLY be synced to backend-B
	rPhoto, _ := store.GetVersionReplicas(ctx, vPhoto.ID)
	if len(rPhoto) != 1 || rPhoto[0].BackendID != bB.ID || rPhoto[0].SyncState != meta.SyncSynced {
		t.Fatalf("expected photo replica only on B, got %+v", rPhoto)
	}
	// /misc.txt should be synced to both A and B
	rMisc, _ := store.GetVersionReplicas(ctx, vMisc.ID)
	if len(rMisc) != 2 {
		t.Fatalf("expected misc replicas on both backends, got %+v", rMisc)
	}

	// Verify physical pack separation: A has 2 packs (notes + misc), B has 2 packs (photos + misc).
	countPacks := func(root string) int {
		n := 0
		entries, _ := os.ReadDir(filepath.Join(root, "packs"))
		for _, de := range entries {
			if !de.IsDir() {
				n++
			}
		}
		return n
	}
	if countPacks(dirA) != 2 || countPacks(dirB) != 2 {
		t.Fatalf("expected 2 isolated packs on A and B, got A=%d B=%d", countPacks(dirA), countPacks(dirB))
	}
}

func startMockTelegramServer(t *testing.T) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	nextMsg := 1
	files := make(map[string][]byte)
	msgFiles := make(map[int]string)
	pinnedMsgID := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if strings.HasPrefix(p, "/file/bot") {
			rest := strings.TrimPrefix(p, "/file/bot")
			parts := strings.SplitN(rest, "/", 2)
			mu.Lock()
			data := files[parts[1]]
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
			return
		}
		rest := strings.TrimPrefix(p, "/bot")
		parts := strings.SplitN(rest, "/", 2)
		method := parts[1]
		writeOK := func(res any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": res})
		}
		switch method {
		case "getMe":
			writeOK(map[string]any{"username": "testbot"})
		case "getChat":
			mu.Lock()
			pid := pinnedMsgID
			fid := msgFiles[pid]
			mu.Unlock()
			res := map[string]any{"id": -100777}
			if pid > 0 {
				res["pinned_message"] = map[string]any{
					"message_id": pid,
					"document":   map[string]any{"file_id": fid},
				}
			}
			writeOK(res)
		case "sendDocument":
			_ = r.ParseMultipartForm(16 << 20)
			f, _, err := r.FormFile("document")
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			data, _ := io.ReadAll(f)
			f.Close()
			mu.Lock()
			mid := nextMsg
			nextMsg++
			fid := fmt.Sprintf("tgfid_%d", mid)
			files[fid] = data
			msgFiles[mid] = fid
			mu.Unlock()
			writeOK(map[string]any{
				"message_id": mid,
				"document":   map[string]any{"file_id": fid, "file_size": len(data)},
			})
		case "getFile":
			fid := r.URL.Query().Get("file_id")
			mu.Lock()
			data, ok := files[fid]
			mu.Unlock()
			if !ok {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 404, "description": "not found"})
				return
			}
			writeOK(map[string]any{"file_path": fid, "file_size": len(data)})
		case "pinChatMessage":
			_ = r.ParseForm()
			mid, _ := strconv.Atoi(r.FormValue("message_id"))
			mu.Lock()
			pinnedMsgID = mid
			mu.Unlock()
			writeOK(true)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestBareMetalRecoveryViaTelegramPinnedManifest(t *testing.T) {
	ctx := context.Background()
	tgSrv := startMockTelegramServer(t)

	// Instance #1
	e1, store1, c1, _ := setupTestEngine(t, func(cfg *config.Config) {
		cfg.Backup.SmallFileThreshold = 64 * 1024
		cfg.Backup.ChunkSize = 32 * 1024
	})
	tgCfg := map[string]any{
		"mode":           storage.TelegramModeHTTPBot,
		"bot_tokens":     []string{"tok1", "tok2"},
		"channel_id":     -100777,
		"api_base_url":   tgSrv.URL,
		"max_chunk_size": 1024 * 1024,
		"rate_limit_ms":  0,
	}
	rawTG, _ := json.Marshal(tgCfg)
	encTG, _ := c1.EncryptSecret(rawTG)
	bTG := &meta.RemoteBackend{
		Name:            "tg-vault",
		DriverType:      "telegram",
		Layout:          meta.LayoutPackEnc,
		Priority:        10,
		EncryptedConfig: encTG,
		Enabled:         true,
	}
	if err := store1.CreateBackend(ctx, bTG); err != nil {
		t.Fatal(err)
	}

	note1 := []byte("Small packed note #1 surviving total server loss!")
	note2 := []byte("Small packed note #2 in same DVP1 pack.")
	big := make([]byte, 80*1024)
	_, _ = rand.Read(big)

	_, v1 := writeTrackedFile(t, e1, store1, "/notes/one.md", note1)
	writeTrackedFile(t, e1, store1, "/notes/two.md", note2)
	_, vBig := writeTrackedFile(t, e1, store1, "/archive/big.bin", big)

	if _, err := e1.FlushNow(ctx); err != nil {
		t.Fatalf("e1 FlushNow: %v", err)
	}

	// Instance #2: brand new empty DB, empty local dir, completely different initial random salt & password!
	e2, store2, _, _ := setupTestEngine(t, nil)
	req := RecoveryRequest{
		Name:           "tg-recovered",
		DriverType:     "telegram",
		Layout:         meta.LayoutPackEnc,
		Priority:       10,
		Config:         tgCfg,
		MasterPassword: "test-master-password", // original Instance #1 master password
	}

	preview, err := e2.PreviewRemoteManifest(ctx, req)
	if err != nil {
		t.Fatalf("PreviewRemoteManifest: %v", err)
	}
	if preview.VersionCount != 3 || preview.ChunkCount < 5 {
		t.Fatalf("unexpected manifest preview: %+v", preview)
	}

	applyRes, err := e2.ApplyRemoteManifest(ctx, req)
	if err != nil {
		t.Fatalf("ApplyRemoteManifest: %v", err)
	}
	if applyRes.Stats.VersionsImported != 3 {
		t.Fatalf("unexpected apply stats: %+v", applyRes.Stats)
	}

	// Verify both small packed note and large chunked binary appear COLD and recall byte-for-byte!
	gotVer, err := store2.GetVersionByID(ctx, v1.ID)
	if err != nil || gotVer.LocalState != meta.LocalStateCold {
		t.Fatalf("expected recovered v1 COLD, got %+v err=%v", gotVer, err)
	}
	var out1 bytes.Buffer
	if err := e2.Recall.StreamVersion(ctx, v1.ID, &out1); err != nil {
		t.Fatalf("recall small note after recovery: %v", err)
	}
	if !bytes.Equal(out1.Bytes(), note1) {
		t.Fatalf("recovered note1 mismatch: got %q", out1.Bytes())
	}
	restoredBig, err := e2.Recall.RestoreVersionToLocal(ctx, vBig.ID, "")
	if err != nil {
		t.Fatalf("recall big binary after recovery: %v", err)
	}
	gotBig, _ := os.ReadFile(restoredBig)
	if !bytes.Equal(gotBig, big) {
		t.Fatalf("recovered big binary mismatch: len %d vs %d", len(gotBig), len(big))
	}
}
