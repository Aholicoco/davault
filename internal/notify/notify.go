package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/davault/davault/internal/crypto"
	"github.com/davault/davault/internal/meta"
	"github.com/davault/davault/internal/storage"
)

const (
	MetaKeyAlertConfig  = "alert_config"
	defaultTGAPIBaseURL = "https://api.telegram.org"
)

type AlertConfig struct {
	Enabled          bool   `json:"enabled"`
	WebhookURL       string `json:"webhook_url"`
	TelegramBotToken string `json:"telegram_bot_token"`
	TelegramChatID   string `json:"telegram_chat_id"`
	TelegramAPIBase  string `json:"telegram_api_base"`
}

func (c AlertConfig) Masked() AlertConfig {
	out := c
	if out.TelegramBotToken != "" {
		out.TelegramBotToken = storage.MaskedSecret
	}
	return out
}

type Notifier struct {
	store  *meta.Store
	cipher *crypto.Cipher
	client *http.Client
}

func NewNotifier(store *meta.Store, cipher *crypto.Cipher) *Notifier {
	return &Notifier{
		store:  store,
		cipher: cipher,
		client: &http.Client{Timeout: 15 * time.Second},
	}
}

func (n *Notifier) GetConfig(ctx context.Context) (AlertConfig, error) {
	var cfg AlertConfig
	enc, ok, err := n.store.GetMeta(ctx, MetaKeyAlertConfig)
	if err != nil || !ok || enc == "" {
		return cfg, err
	}
	raw, err := n.cipher.DecryptSecret(enc)
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func (n *Notifier) SaveConfig(ctx context.Context, incoming AlertConfig) (AlertConfig, error) {
	existing, _ := n.GetConfig(ctx)
	if incoming.TelegramBotToken == "" || incoming.TelegramBotToken == storage.MaskedSecret {
		incoming.TelegramBotToken = existing.TelegramBotToken
	}
	raw, err := json.Marshal(incoming)
	if err != nil {
		return incoming, err
	}
	enc, err := n.cipher.EncryptSecret(raw)
	if err != nil {
		return incoming, err
	}
	if err := n.store.SetMeta(ctx, MetaKeyAlertConfig, enc); err != nil {
		return incoming, err
	}
	return incoming, nil
}

// Reencrypt re-encrypts stored alert_config after Cipher.Adopt during bare-metal recovery.
func (n *Notifier) Reencrypt(ctx context.Context, oldRaw []byte) error {
	if len(oldRaw) == 0 {
		return nil
	}
	enc, err := n.cipher.EncryptSecret(oldRaw)
	if err != nil {
		return err
	}
	return n.store.SetMeta(ctx, MetaKeyAlertConfig, enc)
}

func (n *Notifier) Send(ctx context.Context, title, body string) error {
	cfg, err := n.GetConfig(ctx)
	if err != nil || !cfg.Enabled {
		return err
	}
	return n.deliver(ctx, cfg, title, body)
}

func (n *Notifier) Test(ctx context.Context, cfg AlertConfig) error {
	if cfg.TelegramBotToken == storage.MaskedSecret {
		if existing, err := n.GetConfig(ctx); err == nil {
			cfg.TelegramBotToken = existing.TelegramBotToken
		}
	}
	if cfg.WebhookURL == "" && (cfg.TelegramBotToken == "" || cfg.TelegramChatID == "") {
		return errors.New("请至少配置 Webhook URL 或 Telegram Bot Token + Chat ID")
	}
	return n.deliver(ctx, cfg, "DaVault 测试告警", "如果你收到此消息，说明告警通知通道工作正常。")
}

func (n *Notifier) deliver(ctx context.Context, cfg AlertConfig, title, body string) error {
	var errs []string
	if urlStr := strings.TrimSpace(cfg.WebhookURL); urlStr != "" {
		payload, _ := json.Marshal(map[string]any{
			"title":     title,
			"message":   body,
			"timestamp": time.Now().UTC().Format(time.RFC3339),
			"source":    "davault",
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, urlStr, bytes.NewReader(payload))
		if err != nil {
			errs = append(errs, "webhook: "+err.Error())
		} else {
			req.Header.Set("Content-Type", "application/json")
			resp, err := n.client.Do(req)
			if err != nil {
				errs = append(errs, "webhook: "+err.Error())
			} else {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode < 200 || resp.StatusCode >= 300 {
					errs = append(errs, fmt.Sprintf("webhook HTTP %d", resp.StatusCode))
				}
			}
		}
	}

	if tok := strings.TrimSpace(cfg.TelegramBotToken); tok != "" && strings.TrimSpace(cfg.TelegramChatID) != "" {
		base := strings.TrimRight(strings.TrimSpace(cfg.TelegramAPIBase), "/")
		if base == "" {
			base = defaultTGAPIBaseURL
		}
		endpoint := fmt.Sprintf("%s/bot%s/sendMessage", base, tok)
		payload, _ := json.Marshal(map[string]any{
			"chat_id": cfg.TelegramChatID,
			"text":    fmt.Sprintf("[DaVault] %s\n%s", title, body),
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			errs = append(errs, "telegram: "+err.Error())
		} else {
			req.Header.Set("Content-Type", "application/json")
			resp, err := n.client.Do(req)
			if err != nil {
				errs = append(errs, "telegram: "+err.Error())
			} else {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode < 200 || resp.StatusCode >= 300 {
					errs = append(errs, fmt.Sprintf("telegram HTTP %d", resp.StatusCode))
				}
			}
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}
