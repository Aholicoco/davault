package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	TelegramModeMTProto = "mtproto"
	TelegramModeHTTPBot = "http_bot"

	DefaultTelegramAPIBase     = "https://api.telegram.org"
	DefaultHTTPBotMaxChunkSize = 18 * 1024 * 1024   // safely below 20 MiB getFile download cap
	DefaultMTProtoMaxChunkSize = 1500 * 1024 * 1024 // safely below 2 GiB bot MTProto cap
	TelegramRangeAlignment     = 4096               // MTProto upload.getFile offset alignment
	ManifestFilename           = "manifest_latest.dvman"
)

type TelegramConfig struct {
	Mode              string   `json:"mode"`                // "mtproto" (default) or "http_bot"
	APIID             int      `json:"api_id"`              // required for mtproto
	APIHash           string   `json:"api_hash"`            // required for mtproto
	BotTokens         []string `json:"bot_tokens"`          // 1..N bot tokens (round-robin pool)
	ChannelID         int64    `json:"channel_id"`          // private storage channel ID (e.g. -1001234567890)
	ChannelAccessHash int64    `json:"channel_access_hash"` // optional MTProto channel access hash
	APIBaseURL        string   `json:"api_base_url"`        // http_bot base URL
	MaxChunkSize      int64    `json:"max_chunk_size"`      // part split cap
	RateLimitMS       int      `json:"rate_limit_ms"`       // pacing delay between messages
}

type tgPartRef struct {
	MsgID      int    `json:"msg_id"`
	FileID     string `json:"file_id,omitempty"`
	DocID      int64  `json:"doc_id,omitempty"`
	AccessHash int64  `json:"access_hash,omitempty"`
	FileRefB64 string `json:"file_ref_b64,omitempty"`
	DCID       int    `json:"dc_id,omitempty"`
	Size       int64  `json:"size"`
}

type tgRemoteRef struct {
	Mode      string      `json:"mode"`
	ChannelID int64       `json:"channel_id"`
	Parts     []tgPartRef `json:"parts"`
}

func (r *tgRemoteRef) totalSize() int64 {
	var total int64
	for _, p := range r.Parts {
		total += p.Size
	}
	return total
}

func parseTGRemoteRef(raw string) (*tgRemoteRef, error) {
	var ref tgRemoteRef
	if err := json.Unmarshal([]byte(raw), &ref); err != nil {
		return nil, fmt.Errorf("parse telegram remote_ref: %w", err)
	}
	if len(ref.Parts) == 0 {
		return nil, errors.New("telegram remote_ref has no parts")
	}
	return &ref, nil
}

// normalizeChannelID converts Bot API channel IDs (-1001234567890) and raw MTProto channel IDs (1234567890)
// into both canonical forms.
func normalizeChannelID(id int64) (rawID int64, botChatID string) {
	if id < 0 {
		s := strconv.FormatInt(id, 10)
		if strings.HasPrefix(s, "-100") && len(s) > 4 {
			if parsed, err := strconv.ParseInt(s[4:], 10, 64); err == nil && parsed > 0 {
				return parsed, s
			}
		}
		abs := -id
		return abs, "-100" + strconv.FormatInt(abs, 10)
	}
	return id, "-100" + strconv.FormatInt(id, 10)
}

// alignTelegramRange aligns an arbitrary byte range down to a 4096-byte boundary required by MTProto upload.getFile.
// fetchLen is 0 if length <= 0 (meaning read to EOF).
func alignTelegramRange(offset, length int64) (alignedOffset int64, skipPrefix int64, fetchLen int64) {
	if offset < 0 {
		offset = 0
	}
	rem := offset % TelegramRangeAlignment
	alignedOffset = offset - rem
	skipPrefix = rem
	if length <= 0 {
		return alignedOffset, skipPrefix, 0
	}
	fetchLen = skipPrefix + length
	return alignedOffset, skipPrefix, fetchLen
}

type tgPartSlice struct {
	part   tgPartRef
	offset int64
	length int64
}

// selectOverlappingParts maps a logical [offset, offset+length) range onto only the Telegram sub-parts that intersect it.
func selectOverlappingParts(parts []tgPartRef, offset, length int64) []tgPartSlice {
	if offset < 0 {
		offset = 0
	}
	end := int64(-1)
	if length > 0 {
		end = offset + length
	}
	var out []tgPartSlice
	var cursor int64
	for _, p := range parts {
		pStart := cursor
		pEnd := cursor + p.Size
		cursor = pEnd

		if pEnd <= offset {
			continue
		}
		if end >= 0 && pStart >= end {
			break
		}
		localStart := int64(0)
		if offset > pStart {
			localStart = offset - pStart
		}
		localEnd := p.Size
		if end >= 0 && end < pEnd {
			localEnd = end - pStart
		}
		if localEnd > localStart {
			out = append(out, tgPartSlice{
				part:   p,
				offset: localStart,
				length: localEnd - localStart,
			})
		}
	}
	return out
}

func cleanBotTokens(tokens []string) []string {
	var out []string
	for _, t := range tokens {
		s := strings.TrimSpace(t)
		if s != "" && s != MaskedSecret {
			out = append(out, s)
		}
	}
	return out
}

// NewTelegramDriver constructs either the Multi-Bot MTProto driver (default) or the HTTP Bot API fallback driver.
func NewTelegramDriver(configJSON []byte) (BackendDriver, error) {
	var cfg TelegramConfig
	if err := json.Unmarshal(configJSON, &cfg); err != nil {
		return nil, fmt.Errorf("parse telegram config: %w", err)
	}
	cfg.BotTokens = cleanBotTokens(cfg.BotTokens)
	if len(cfg.BotTokens) == 0 {
		return nil, errors.New("telegram bot_tokens must contain at least one valid token")
	}
	if cfg.ChannelID == 0 {
		return nil, errors.New("telegram channel_id is required")
	}
	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	if mode == "" {
		mode = TelegramModeMTProto
	}
	cfg.Mode = mode
	if cfg.RateLimitMS < 0 {
		cfg.RateLimitMS = 0
	}

	switch mode {
	case TelegramModeHTTPBot:
		return newTelegramHTTPDriver(cfg)
	case TelegramModeMTProto:
		return newTelegramMTProtoDriver(cfg)
	default:
		return nil, fmt.Errorf("unsupported telegram mode %q (expected mtproto or http_bot)", mode)
	}
}
