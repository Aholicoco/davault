package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/davault/davault/internal/crypto"
	"github.com/davault/davault/internal/meta"
	"github.com/davault/davault/internal/storage"
)

func TestNotifierSaveMaskAndSend(t *testing.T) {
	ctx := context.Background()
	store, err := meta.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c, err := crypto.NewCipher("notify-test-key", nil)
	if err != nil {
		t.Fatal(err)
	}

	gotWebhook := false
	gotTG := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/hook":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["title"] != "" {
				gotWebhook = true
			}
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			gotTG = true
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true,"result":{}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	n := NewNotifier(store, c)
	saved, err := n.SaveConfig(ctx, AlertConfig{
		Enabled:          true,
		WebhookURL:       srv.URL + "/hook",
		TelegramBotToken: "123:SECRET",
		TelegramChatID:   "-100123",
		TelegramAPIBase:  srv.URL,
	})
	if err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	if saved.Masked().TelegramBotToken != storage.MaskedSecret {
		t.Fatalf("expected token masked")
	}

	// Updating with masked token preserves original secret.
	saved2, err := n.SaveConfig(ctx, AlertConfig{
		Enabled:          true,
		WebhookURL:       srv.URL + "/hook",
		TelegramBotToken: storage.MaskedSecret,
		TelegramChatID:   "-100456",
		TelegramAPIBase:  srv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	if saved2.TelegramBotToken != "123:SECRET" || saved2.TelegramChatID != "-100456" {
		t.Fatalf("expected secret preserved, got %+v", saved2)
	}

	if err := n.Send(ctx, "备份失败", "S3 不可达"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if !gotWebhook || !gotTG {
		t.Fatalf("expected both webhook and telegram delivered: webhook=%v tg=%v", gotWebhook, gotTG)
	}
}
