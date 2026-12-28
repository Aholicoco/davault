package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type telegramHTTPDriver struct {
	cfg       TelegramConfig
	baseURL   string
	botChatID string
	client    *http.Client
	rr        atomic.Uint64
}

func newTelegramHTTPDriver(cfg TelegramConfig) (BackendDriver, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.APIBaseURL), "/")
	if base == "" {
		base = DefaultTelegramAPIBase
	}
	if cfg.MaxChunkSize <= 0 {
		cfg.MaxChunkSize = DefaultHTTPBotMaxChunkSize
	}
	_, botChatID := normalizeChannelID(cfg.ChannelID)
	return &telegramHTTPDriver{
		cfg:       cfg,
		baseURL:   base,
		botChatID: botChatID,
		client:    &http.Client{Timeout: 120 * time.Second},
	}, nil
}

func (d *telegramHTTPDriver) Type() string { return "telegram" }

func (d *telegramHTTPDriver) nextToken() string {
	idx := d.rr.Add(1) - 1
	return d.cfg.BotTokens[idx%uint64(len(d.cfg.BotTokens))]
}

func (d *telegramHTTPDriver) pace(ctx context.Context) error {
	if d.cfg.RateLimitMS <= 0 {
		return nil
	}
	t := time.NewTimer(time.Duration(d.cfg.RateLimitMS) * time.Millisecond)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

type tgAPIResponse struct {
	OK          bool            `json:"ok"`
	Description string          `json:"description"`
	ErrorCode   int             `json:"error_code"`
	Result      json.RawMessage `json:"result"`
	Parameters  struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

func (d *telegramHTTPDriver) callJSON(ctx context.Context, method, token string, reqFn func() (*http.Request, error), out any) error {
	for attempt := 0; attempt < 4; attempt++ {
		req, err := reqFn()
		if err != nil {
			return err
		}
		resp, err := d.client.Do(req)
		if err != nil {
			return fmt.Errorf("telegram %s: %w", method, err)
		}
		body, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("telegram %s read: %w", method, readErr)
		}
		var apiResp tgAPIResponse
		if err := json.Unmarshal(body, &apiResp); err != nil {
			return fmt.Errorf("telegram %s HTTP %d bad json: %s", method, resp.StatusCode, strings.TrimSpace(string(body)))
		}
		if apiResp.OK {
			if out != nil && len(apiResp.Result) > 0 {
				if err := json.Unmarshal(apiResp.Result, out); err != nil {
					return fmt.Errorf("telegram %s decode result: %w", method, err)
				}
			}
			return nil
		}
		if apiResp.ErrorCode == http.StatusTooManyRequests && apiResp.Parameters.RetryAfter > 0 && attempt < 3 {
			wait := time.Duration(apiResp.Parameters.RetryAfter) * time.Second
			if wait > 30*time.Second {
				wait = 30 * time.Second
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			continue
		}
		return fmt.Errorf("telegram %s failed (%d): %s", method, apiResp.ErrorCode, apiResp.Description)
	}
	return fmt.Errorf("telegram %s exceeded retry attempts", method)
}

func (d *telegramHTTPDriver) uploadPart(ctx context.Context, filename, caption string, data []byte) (*tgPartRef, error) {
	if err := d.pace(ctx); err != nil {
		return nil, err
	}
	token := d.nextToken()
	endpoint := fmt.Sprintf("%s/bot%s/sendDocument", d.baseURL, token)

	var msg struct {
		MessageID int `json:"message_id"`
		Document  struct {
			FileID   string `json:"file_id"`
			FileSize int64  `json:"file_size"`
		} `json:"document"`
	}
	err := d.callJSON(ctx, "sendDocument", token, func() (*http.Request, error) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("chat_id", d.botChatID)
		if caption != "" {
			_ = mw.WriteField("caption", caption)
		}
		fw, err := mw.CreateFormFile("document", filename)
		if err != nil {
			return nil, err
		}
		if _, err := fw.Write(data); err != nil {
			return nil, err
		}
		if err := mw.Close(); err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &buf)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", mw.FormDataContentType())
		return req, nil
	}, &msg)
	if err != nil {
		return nil, err
	}
	if msg.Document.FileID == "" {
		return nil, errors.New("telegram sendDocument returned empty file_id")
	}
	partSize := int64(len(data))
	if msg.Document.FileSize > 0 {
		partSize = msg.Document.FileSize
	}
	return &tgPartRef{
		MsgID:  msg.MessageID,
		FileID: msg.Document.FileID,
		Size:   partSize,
	}, nil
}

func (d *telegramHTTPDriver) Put(ctx context.Context, key string, r io.Reader, size int64) (*PutResult, error) {
	baseName := path.Base(strings.ReplaceAll(key, "\\", "/"))
	if baseName == "" || baseName == "." {
		baseName = "object.bin"
	}

	var parts []tgPartRef
	var total int64
	buf := make([]byte, d.cfg.MaxChunkSize)
	for idx := 0; ; idx++ {
		n, readErr := io.ReadFull(r, buf)
		if readErr == io.EOF {
			if idx == 0 {
				// Upload empty file as a single 0-byte document.
				part, err := d.uploadPart(ctx, baseName, key, nil)
				if err != nil {
					return nil, err
				}
				parts = append(parts, *part)
			}
			break
		}
		if readErr != nil && readErr != io.ErrUnexpectedEOF {
			return nil, readErr
		}
		partName := baseName
		if readErr != io.ErrUnexpectedEOF || idx > 0 {
			partName = fmt.Sprintf("%s.part%03d", baseName, idx)
		}
		caption := key
		if idx > 0 {
			caption = fmt.Sprintf("%s#part%d", key, idx)
		}
		part, err := d.uploadPart(ctx, partName, caption, buf[:n])
		if err != nil {
			return nil, err
		}
		parts = append(parts, *part)
		total += int64(n)
		if readErr == io.ErrUnexpectedEOF {
			break
		}
	}

	refJSON, err := json.Marshal(tgRemoteRef{
		Mode:      TelegramModeHTTPBot,
		ChannelID: d.cfg.ChannelID,
		Parts:     parts,
	})
	if err != nil {
		return nil, err
	}
	return &PutResult{
		RemoteRef: string(refJSON),
		Size:      total,
	}, nil
}

func (d *telegramHTTPDriver) fetchFileBytes(ctx context.Context, fileID string) ([]byte, error) {
	token := d.nextToken()
	var fileInfo struct {
		FilePath string `json:"file_path"`
	}
	getFileURL := fmt.Sprintf("%s/bot%s/getFile?file_id=%s", d.baseURL, token, url.QueryEscape(fileID))
	if err := d.callJSON(ctx, "getFile", token, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, getFileURL, nil)
	}, &fileInfo); err != nil {
		return nil, err
	}
	if fileInfo.FilePath == "" {
		return nil, errors.New("telegram getFile returned empty file_path")
	}
	dlURL := fmt.Sprintf("%s/file/bot%s/%s", d.baseURL, token, strings.TrimLeft(fileInfo.FilePath, "/"))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("telegram download file: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("telegram download HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

func (d *telegramHTTPDriver) GetRange(ctx context.Context, key string, remoteRef string, offset int64, length int64) (io.ReadCloser, error) {
	ref, err := parseTGRemoteRef(remoteRef)
	if err != nil {
		return nil, err
	}
	slices := selectOverlappingParts(ref.Parts, offset, length)
	if len(slices) == 0 {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}

	var out bytes.Buffer
	for _, sl := range slices {
		raw, err := d.fetchFileBytes(ctx, sl.part.FileID)
		if err != nil {
			return nil, err
		}
		start := sl.offset
		end := sl.offset + sl.length
		if start > int64(len(raw)) {
			start = int64(len(raw))
		}
		if end > int64(len(raw)) {
			end = int64(len(raw))
		}
		out.Write(raw[start:end])
	}
	return io.NopCloser(bytes.NewReader(out.Bytes())), nil
}

func (d *telegramHTTPDriver) Delete(ctx context.Context, key string, remoteRef string) error {
	ref, err := parseTGRemoteRef(remoteRef)
	if err != nil {
		return err
	}
	for _, p := range ref.Parts {
		if p.MsgID <= 0 {
			continue
		}
		token := d.nextToken()
		endpoint := fmt.Sprintf("%s/bot%s/deleteMessage", d.baseURL, token)
		payload, _ := json.Marshal(map[string]any{
			"chat_id":    d.botChatID,
			"message_id": p.MsgID,
		})
		if err := d.callJSON(ctx, "deleteMessage", token, func() (*http.Request, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
			if err != nil {
				return nil, err
			}
			req.Header.Set("Content-Type", "application/json")
			return req, nil
		}, nil); err != nil {
			return err
		}
	}
	return nil
}

func (d *telegramHTTPDriver) Stat(ctx context.Context, key string, remoteRef string) (int64, error) {
	ref, err := parseTGRemoteRef(remoteRef)
	if err != nil {
		return 0, err
	}
	if len(ref.Parts) > 0 && ref.Parts[0].FileID != "" {
		token := d.nextToken()
		var fi struct {
			FileSize int64 `json:"file_size"`
		}
		u := fmt.Sprintf("%s/bot%s/getFile?file_id=%s", d.baseURL, token, url.QueryEscape(ref.Parts[0].FileID))
		if err := d.callJSON(ctx, "getFile", token, func() (*http.Request, error) {
			return http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		}, &fi); err != nil {
			return 0, err
		}
	}
	return ref.totalSize(), nil
}

func (d *telegramHTTPDriver) TestConnection(ctx context.Context) error {
	for i, token := range d.cfg.BotTokens {
		var me struct {
			Username string `json:"username"`
		}
		u := fmt.Sprintf("%s/bot%s/getMe", d.baseURL, token)
		if err := d.callJSON(ctx, "getMe", token, func() (*http.Request, error) {
			return http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		}, &me); err != nil {
			return fmt.Errorf("bot[%d] getMe failed: %w", i, err)
		}
	}
	token := d.cfg.BotTokens[0]
	var chat struct {
		ID int64 `json:"id"`
	}
	u := fmt.Sprintf("%s/bot%s/getChat?chat_id=%s", d.baseURL, token, url.QueryEscape(d.botChatID))
	if err := d.callJSON(ctx, "getChat", token, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	}, &chat); err != nil {
		return fmt.Errorf("channel %s getChat failed: %w", d.botChatID, err)
	}
	return nil
}

// PutPinnedManifest uploads the latest encrypted manifest snapshot and pins it silently in the channel.
func (d *telegramHTTPDriver) PutPinnedManifest(ctx context.Context, data []byte) (*PutResult, error) {
	part, err := d.uploadPart(ctx, ManifestFilename, "DaVault Manifest Snapshot", data)
	if err != nil {
		return nil, err
	}
	token := d.nextToken()
	endpoint := fmt.Sprintf("%s/bot%s/pinChatMessage", d.baseURL, token)
	form := url.Values{}
	form.Set("chat_id", d.botChatID)
	form.Set("message_id", strconv.Itoa(part.MsgID))
	form.Set("disable_notification", "true")
	if err := d.callJSON(ctx, "pinChatMessage", token, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return req, nil
	}, nil); err != nil {
		return nil, err
	}
	refJSON, _ := json.Marshal(tgRemoteRef{
		Mode:      TelegramModeHTTPBot,
		ChannelID: d.cfg.ChannelID,
		Parts:     []tgPartRef{*part},
	})
	return &PutResult{RemoteRef: string(refJSON), Size: int64(len(data))}, nil
}

// GetPinnedManifest fetches the latest pinned manifest snapshot from the storage channel using getChat.
func (d *telegramHTTPDriver) GetPinnedManifest(ctx context.Context) ([]byte, error) {
	token := d.nextToken()
	var chat struct {
		PinnedMessage *struct {
			Document *struct {
				FileID string `json:"file_id"`
			} `json:"document"`
		} `json:"pinned_message"`
	}
	u := fmt.Sprintf("%s/bot%s/getChat?chat_id=%s", d.baseURL, token, url.QueryEscape(d.botChatID))
	if err := d.callJSON(ctx, "getChat", token, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	}, &chat); err != nil {
		return nil, err
	}
	if chat.PinnedMessage == nil || chat.PinnedMessage.Document == nil || chat.PinnedMessage.Document.FileID == "" {
		return nil, errors.New("no pinned manifest document found in telegram channel")
	}
	return d.fetchFileBytes(ctx, chat.PinnedMessage.Document.FileID)
}

func (d *telegramHTTPDriver) Close() error { return nil }
