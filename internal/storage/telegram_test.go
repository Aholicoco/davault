package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestTelegramHelpersAndValidation(t *testing.T) {
	raw, botChat := normalizeChannelID(-1001234567890)
	if raw != 1234567890 || botChat != "-1001234567890" {
		t.Fatalf("normalizeChannelID(-100...) = (%d, %q)", raw, botChat)
	}
	raw2, botChat2 := normalizeChannelID(1234567890)
	if raw2 != 1234567890 || botChat2 != "-1001234567890" {
		t.Fatalf("normalizeChannelID(raw) = (%d, %q)", raw2, botChat2)
	}

	aligned, skip, fetch := alignTelegramRange(5000, 1000)
	if aligned != 4096 || skip != 904 || fetch != 1904 {
		t.Fatalf("alignTelegramRange got (%d, %d, %d)", aligned, skip, fetch)
	}
	aligned2, skip2, fetch2 := alignTelegramRange(8192, 0)
	if aligned2 != 8192 || skip2 != 0 || fetch2 != 0 {
		t.Fatalf("alignTelegramRange EOF got (%d, %d, %d)", aligned2, skip2, fetch2)
	}

	// MTProto config requires api_id and api_hash.
	badCfg, _ := json.Marshal(TelegramConfig{
		Mode:      TelegramModeMTProto,
		BotTokens: []string{"123:abc"},
		ChannelID: -1001,
	})
	if _, err := NewTelegramDriver(badCfg); err == nil {
		t.Fatalf("expected mtproto config validation failure without api_id/api_hash")
	}

	// Valid MTProto construction (does not connect until used).
	okCfg, _ := json.Marshal(TelegramConfig{
		Mode:      TelegramModeMTProto,
		APIID:     12345,
		APIHash:   "hash123",
		BotTokens: []string{"123:abc", "456:def"},
		ChannelID: -1001234567890,
	})
	drv, err := NewTelegramDriver(okCfg)
	if err != nil {
		t.Fatalf("NewTelegramDriver mtproto: %v", err)
	}
	_ = drv.Close()
}

func TestTelegramHTTPBotDriverAndPinnedManifest(t *testing.T) {
	var mu sync.Mutex
	nextMsg := 1
	files := make(map[string][]byte)
	msgFiles := make(map[int]string)
	pinnedMsgID := 0
	seenTokens := make(map[string]int)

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
		if !strings.HasPrefix(p, "/bot") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		rest := strings.TrimPrefix(p, "/bot")
		parts := strings.SplitN(rest, "/", 2)
		token, method := parts[0], parts[1]

		mu.Lock()
		seenTokens[token]++
		mu.Unlock()

		writeOK := func(res any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": res})
		}

		switch method {
		case "getMe":
			writeOK(map[string]any{"username": "mockbot"})
		case "getChat":
			mu.Lock()
			pid := pinnedMsgID
			fid := msgFiles[pid]
			mu.Unlock()
			res := map[string]any{"id": -100999}
			if pid > 0 {
				res["pinned_message"] = map[string]any{
					"message_id": pid,
					"document":   map[string]any{"file_id": fid},
				}
			}
			writeOK(res)
		case "sendDocument":
			if err := r.ParseMultipartForm(16 << 20); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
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
			fid := fmt.Sprintf("fid_%d", mid)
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
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 400, "description": "not found"})
				return
			}
			writeOK(map[string]any{"file_path": fid, "file_size": len(data)})
		case "deleteMessage":
			var req struct {
				MessageID int `json:"message_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			if fid, ok := msgFiles[req.MessageID]; ok {
				delete(files, fid)
				delete(msgFiles, req.MessageID)
			}
			mu.Unlock()
			writeOK(true)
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
	defer srv.Close()

	cfg, _ := json.Marshal(TelegramConfig{
		Mode:         TelegramModeHTTPBot,
		BotTokens:    []string{"tokA", "tokB"},
		ChannelID:    -100999,
		APIBaseURL:   srv.URL,
		MaxChunkSize: 10, // force multi-part splitting!
		RateLimitMS:  0,
	})
	drv, err := NewTelegramDriver(cfg)
	if err != nil {
		t.Fatalf("NewTelegramDriver http_bot: %v", err)
	}
	ctx := context.Background()

	if err := drv.TestConnection(ctx); err != nil {
		t.Fatalf("TestConnection: %v", err)
	}

	payload := []byte("0123456789abcdefghijKLMNO")
	res, err := drv.Put(ctx, "packs/p1.dvp", bytes.NewReader(payload), int64(len(payload)))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	ref, err := parseTGRemoteRef(res.RemoteRef)
	if err != nil || len(ref.Parts) != 3 {
		t.Fatalf("expected 3 sub-parts (25 bytes / 10), got %+v err=%v", ref, err)
	}

	// Verify multi-bot rotation used both tokens.
	mu.Lock()
	cA, cB := seenTokens["tokA"], seenTokens["tokB"]
	mu.Unlock()
	if cA == 0 || cB == 0 {
		t.Fatalf("expected both bots used via round-robin, tokA=%d tokB=%d", cA, cB)
	}

	// Cross-part Range read spanning parts 0, 1, and 2!
	rc, err := drv.GetRange(ctx, "packs/p1.dvp", res.RemoteRef, 7, 15)
	if err != nil {
		t.Fatalf("GetRange cross-part: %v", err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != string(payload[7:22]) {
		t.Fatalf("cross-part slice got %q want %q", got, payload[7:22])
	}

	st, err := drv.Stat(ctx, "packs/p1.dvp", res.RemoteRef)
	if err != nil || st != int64(len(payload)) {
		t.Fatalf("Stat got %d err=%v", st, err)
	}

	// Pinned manifest backup & recovery
	pinner := drv.(ManifestPinner)
	manifestBlob := []byte("DVM1_MOCK_ENCRYPTED_MANIFEST_BYTES")
	if _, err := pinner.PutPinnedManifest(ctx, manifestBlob); err != nil {
		t.Fatalf("PutPinnedManifest: %v", err)
	}
	gotManifest, err := pinner.GetPinnedManifest(ctx)
	if err != nil || !bytes.Equal(gotManifest, manifestBlob) {
		t.Fatalf("GetPinnedManifest mismatch: got=%q err=%v", gotManifest, err)
	}

	if err := drv.Delete(ctx, "packs/p1.dvp", res.RemoteRef); err != nil {
		t.Fatalf("Delete: %v", err)
	}
}

func TestMaskAndMergeTelegramArraySecrets(t *testing.T) {
	orig := []byte(`{"mode":"mtproto","api_id":1,"api_hash":"secret-hash","bot_tokens":["tok1","tok2"],"channel_id":-1001}`)
	masked, err := MaskConfig("telegram", orig)
	if err != nil {
		t.Fatal(err)
	}
	if masked["api_hash"] != MaskedSecret {
		t.Fatalf("expected api_hash masked, got %v", masked["api_hash"])
	}
	toks, ok := masked["bot_tokens"].([]string)
	if !ok || len(toks) != 1 || toks[0] != MaskedSecret {
		t.Fatalf("expected bot_tokens masked as [••••], got %#v", masked["bot_tokens"])
	}
	incoming := []byte(`{"mode":"mtproto","api_id":2,"api_hash":"` + MaskedSecret + `","bot_tokens":["` + MaskedSecret + `"],"channel_id":-1001}`)
	merged, err := MergeSecrets("telegram", orig, incoming)
	if err != nil {
		t.Fatal(err)
	}
	var out TelegramConfig
	_ = json.Unmarshal(merged, &out)
	if out.APIID != 2 || out.APIHash != "secret-hash" || len(out.BotTokens) != 2 || out.BotTokens[0] != "tok1" {
		t.Fatalf("unexpected merged telegram config: %+v", out)
	}
}
