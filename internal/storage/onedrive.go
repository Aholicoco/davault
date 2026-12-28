package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	DefaultOneDriveAuthBase  = "https://login.microsoftonline.com"
	DefaultOneDriveGraphBase = "https://graph.microsoft.com/v1.0"
	DefaultOneDriveSimpleLim = 4 * 1024 * 1024
	oneDriveFragmentUnit     = 320 * 1024
	oneDriveDefaultFragSize  = 20 * oneDriveFragmentUnit // 6.4 MiB (multiple of 320 KiB)
)

type OneDriveConfig struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	TenantID     string `json:"tenant_id"`
	RefreshToken string `json:"refresh_token"`
	DriveID      string `json:"drive_id"`
	Prefix       string `json:"prefix"`
	AuthBaseURL  string `json:"auth_base_url"`
	GraphBaseURL string `json:"graph_base_url"`
	SimpleLimit  int64  `json:"simple_limit"`
}

type oneDriveRef struct {
	ItemID string `json:"item_id"`
	Path   string `json:"path"`
}

type OneDriveDriver struct {
	mu           sync.Mutex
	cfg          OneDriveConfig
	accessToken  string
	expiresAt    time.Time
	onConfigSave func([]byte)
	client       *http.Client
	redirClient  *http.Client
}

func NewOneDriveDriver(configJSON []byte) (BackendDriver, error) {
	var cfg OneDriveConfig
	if err := json.Unmarshal(configJSON, &cfg); err != nil {
		return nil, fmt.Errorf("parse onedrive config: %w", err)
	}
	if strings.TrimSpace(cfg.ClientID) == "" || strings.TrimSpace(cfg.RefreshToken) == "" {
		return nil, errors.New("onedrive client_id and refresh_token are required")
	}
	if strings.TrimSpace(cfg.TenantID) == "" {
		cfg.TenantID = "common"
	}
	if strings.TrimSpace(cfg.AuthBaseURL) == "" {
		cfg.AuthBaseURL = DefaultOneDriveAuthBase
	}
	cfg.AuthBaseURL = strings.TrimRight(cfg.AuthBaseURL, "/")
	if strings.TrimSpace(cfg.GraphBaseURL) == "" {
		cfg.GraphBaseURL = DefaultOneDriveGraphBase
	}
	cfg.GraphBaseURL = strings.TrimRight(cfg.GraphBaseURL, "/")
	if cfg.SimpleLimit <= 0 {
		cfg.SimpleLimit = DefaultOneDriveSimpleLim
	}

	// Custom redirect client strips Authorization header when redirected to a different host
	// (e.g., SharePoint/CDN pre-authenticated download URL) while keeping Range header intact.
	redirClient := &http.Client{
		Timeout: 120 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many redirects")
			}
			prev := via[len(via)-1]
			if !strings.EqualFold(req.URL.Host, prev.URL.Host) {
				req.Header.Del("Authorization")
			}
			if rng := prev.Header.Get("Range"); rng != "" && req.Header.Get("Range") == "" {
				req.Header.Set("Range", rng)
			}
			return nil
		},
	}

	return &OneDriveDriver{
		cfg:         cfg,
		client:      &http.Client{Timeout: 120 * time.Second},
		redirClient: redirClient,
	}, nil
}

func (d *OneDriveDriver) Type() string { return "onedrive" }

func (d *OneDriveDriver) SetOnConfigUpdate(fn func(newConfigJSON []byte)) {
	d.mu.Lock()
	d.onConfigSave = fn
	d.mu.Unlock()
}

func (d *OneDriveDriver) drivePrefix() string {
	if id := strings.TrimSpace(d.cfg.DriveID); id != "" {
		return "/drives/" + url.PathEscape(id)
	}
	return "/me/drive"
}

func encodeGraphPath(p string) string {
	parts := strings.Split(strings.Trim(strings.ReplaceAll(p, "\\", "/"), "/"), "/")
	enc := make([]string, 0, len(parts))
	for _, seg := range parts {
		if seg != "" {
			enc = append(enc, url.PathEscape(seg))
		}
	}
	return strings.Join(enc, "/")
}

func (d *OneDriveDriver) getAccessToken(ctx context.Context) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.accessToken != "" && time.Now().Before(d.expiresAt.Add(-60*time.Second)) {
		return d.accessToken, nil
	}
	form := url.Values{}
	form.Set("client_id", d.cfg.ClientID)
	if d.cfg.ClientSecret != "" {
		form.Set("client_secret", d.cfg.ClientSecret)
	}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", d.cfg.RefreshToken)
	form.Set("scope", "Files.ReadWrite offline_access")

	tokenURL := fmt.Sprintf("%s/%s/oauth2/v2.0/token", d.cfg.AuthBaseURL, url.PathEscape(d.cfg.TenantID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := d.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("onedrive token refresh: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("onedrive token refresh HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tok); err != nil {
		return "", fmt.Errorf("onedrive decode token: %w", err)
	}
	if tok.AccessToken == "" {
		return "", errors.New("onedrive token response missing access_token")
	}
	d.accessToken = tok.AccessToken
	if tok.ExpiresIn <= 0 {
		tok.ExpiresIn = 3600
	}
	d.expiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second)
	if tok.RefreshToken != "" && tok.RefreshToken != d.cfg.RefreshToken {
		d.cfg.RefreshToken = tok.RefreshToken
		if d.onConfigSave != nil {
			if updated, err := json.Marshal(d.cfg); err == nil {
				d.onConfigSave(updated)
			}
		}
	}
	return d.accessToken, nil
}

func (d *OneDriveDriver) Put(ctx context.Context, key string, r io.Reader, size int64) (*PutResult, error) {
	token, err := d.getAccessToken(ctx)
	if err != nil {
		return nil, err
	}
	fullPath := joinPrefixKey(d.cfg.Prefix, key)
	encoded := encodeGraphPath(fullPath)

	// Determine whether simple upload or chunked upload session should be used.
	if size >= 0 && size <= d.cfg.SimpleLimit {
		data, err := io.ReadAll(r)
		if err != nil {
			return nil, err
		}
		endpoint := fmt.Sprintf("%s%s/root:/%s:/content", d.cfg.GraphBaseURL, d.drivePrefix(), encoded)
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/octet-stream")
		req.ContentLength = int64(len(data))
		resp, err := d.client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("onedrive simple PUT %q: %w", fullPath, err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("onedrive simple PUT HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		var item struct {
			ID   string `json:"id"`
			Size int64  `json:"size"`
		}
		_ = json.Unmarshal(body, &item)
		ref, _ := json.Marshal(oneDriveRef{ItemID: item.ID, Path: fullPath})
		sz := int64(len(data))
		if item.Size > 0 {
			sz = item.Size
		}
		return &PutResult{RemoteRef: string(ref), Size: sz}, nil
	}

	// Chunked upload session for large files (or unknown size buffered first).
	var totalSize int64
	var src io.Reader = r
	if size < 0 {
		buf, err := io.ReadAll(r)
		if err != nil {
			return nil, err
		}
		totalSize = int64(len(buf))
		src = bytes.NewReader(buf)
	} else {
		totalSize = size
	}

	sessionURL := fmt.Sprintf("%s%s/root:/%s:/createUploadSession", d.cfg.GraphBaseURL, d.drivePrefix(), encoded)
	sessionBody, _ := json.Marshal(map[string]any{
		"item": map[string]any{
			"@microsoft.graph.conflictBehavior": "replace",
		},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sessionURL, bytes.NewReader(sessionBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("onedrive createUploadSession: %w", err)
	}
	sBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("onedrive createUploadSession HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(sBody)))
	}
	var sessionRes struct {
		UploadURL string `json:"uploadUrl"`
	}
	if err := json.Unmarshal(sBody, &sessionRes); err != nil || sessionRes.UploadURL == "" {
		return nil, fmt.Errorf("onedrive invalid uploadUrl response: %s", string(sBody))
	}

	fragSize := int64(oneDriveDefaultFragSize)
	if d.cfg.SimpleLimit < fragSize {
		fragSize = (d.cfg.SimpleLimit / oneDriveFragmentUnit) * oneDriveFragmentUnit
		if fragSize <= 0 {
			fragSize = oneDriveFragmentUnit
		}
	}

	var offset int64
	var itemID string
	buf := make([]byte, fragSize)
	for offset < totalSize {
		toRead := fragSize
		if totalSize-offset < toRead {
			toRead = totalSize - offset
		}
		n, err := io.ReadFull(src, buf[:toRead])
		if err != nil && err != io.ErrUnexpectedEOF {
			return nil, err
		}
		end := offset + int64(n) - 1
		// Pre-authenticated uploadUrl MUST NOT carry Authorization header.
		preq, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionRes.UploadURL, bytes.NewReader(buf[:n]))
		if err != nil {
			return nil, err
		}
		preq.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, end, totalSize))
		preq.ContentLength = int64(n)
		presp, err := d.client.Do(preq)
		if err != nil {
			return nil, fmt.Errorf("onedrive upload fragment %d-%d: %w", offset, end, err)
		}
		pBody, _ := io.ReadAll(presp.Body)
		presp.Body.Close()
		if presp.StatusCode < 200 || presp.StatusCode >= 300 {
			return nil, fmt.Errorf("onedrive upload fragment HTTP %d: %s", presp.StatusCode, strings.TrimSpace(string(pBody)))
		}
		if presp.StatusCode == http.StatusOK || presp.StatusCode == http.StatusCreated {
			var item struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(pBody, &item)
			itemID = item.ID
		}
		offset += int64(n)
	}
	ref, _ := json.Marshal(oneDriveRef{ItemID: itemID, Path: fullPath})
	return &PutResult{RemoteRef: string(ref), Size: totalSize}, nil
}

func (d *OneDriveDriver) parseRef(key, remoteRef string) oneDriveRef {
	if strings.HasPrefix(strings.TrimSpace(remoteRef), "{") {
		var ref oneDriveRef
		if err := json.Unmarshal([]byte(remoteRef), &ref); err == nil {
			if ref.Path == "" {
				ref.Path = joinPrefixKey(d.cfg.Prefix, key)
			}
			return ref
		}
	}
	return oneDriveRef{Path: joinPrefixKey(d.cfg.Prefix, key)}
}

func (d *OneDriveDriver) GetRange(ctx context.Context, key string, remoteRef string, offset int64, length int64) (io.ReadCloser, error) {
	token, err := d.getAccessToken(ctx)
	if err != nil {
		return nil, err
	}
	ref := d.parseRef(key, remoteRef)
	var endpoint string
	if ref.ItemID != "" {
		endpoint = fmt.Sprintf("%s%s/items/%s/content", d.cfg.GraphBaseURL, d.drivePrefix(), url.PathEscape(ref.ItemID))
	} else {
		endpoint = fmt.Sprintf("%s%s/root:/%s:/content", d.cfg.GraphBaseURL, d.drivePrefix(), encodeGraphPath(ref.Path))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if offset > 0 || length > 0 {
		if length > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
		} else {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		}
	}
	resp, err := d.redirClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("onedrive GET %q: %w", ref.Path, err)
	}
	if resp.StatusCode == http.StatusPartialContent {
		return resp.Body, nil
	}
	if resp.StatusCode == http.StatusOK {
		if offset > 0 {
			if _, err := io.CopyN(io.Discard, resp.Body, offset); err != nil {
				resp.Body.Close()
				return nil, err
			}
		}
		if length > 0 {
			return &limitReadCloser{r: io.LimitReader(resp.Body, length), c: resp.Body}, nil
		}
		return resp.Body, nil
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	resp.Body.Close()
	return nil, fmt.Errorf("onedrive GET HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
}

func (d *OneDriveDriver) Delete(ctx context.Context, key string, remoteRef string) error {
	token, err := d.getAccessToken(ctx)
	if err != nil {
		return err
	}
	ref := d.parseRef(key, remoteRef)
	var endpoint string
	if ref.ItemID != "" {
		endpoint = fmt.Sprintf("%s%s/items/%s", d.cfg.GraphBaseURL, d.drivePrefix(), url.PathEscape(ref.ItemID))
	} else {
		endpoint = fmt.Sprintf("%s%s/root:/%s", d.cfg.GraphBaseURL, d.drivePrefix(), encodeGraphPath(ref.Path))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return nil
	}
	return fmt.Errorf("onedrive DELETE HTTP %d", resp.StatusCode)
}

func (d *OneDriveDriver) Stat(ctx context.Context, key string, remoteRef string) (int64, error) {
	token, err := d.getAccessToken(ctx)
	if err != nil {
		return 0, err
	}
	ref := d.parseRef(key, remoteRef)
	var endpoint string
	if ref.ItemID != "" {
		endpoint = fmt.Sprintf("%s%s/items/%s?$select=id,size", d.cfg.GraphBaseURL, d.drivePrefix(), url.PathEscape(ref.ItemID))
	} else {
		endpoint = fmt.Sprintf("%s%s/root:/%s?$select=id,size", d.cfg.GraphBaseURL, d.drivePrefix(), encodeGraphPath(ref.Path))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := d.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("onedrive Stat HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var item struct {
		Size int64 `json:"size"`
	}
	if err := json.Unmarshal(body, &item); err != nil {
		return 0, err
	}
	return item.Size, nil
}

func (d *OneDriveDriver) TestConnection(ctx context.Context) error {
	token, err := d.getAccessToken(ctx)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s%s", d.cfg.GraphBaseURL, d.drivePrefix())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("onedrive test connection: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("onedrive test HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

func (d *OneDriveDriver) Close() error { return nil }

// OneDriveAuthURL constructs the OAuth2 authorization URL for Microsoft Graph.
func OneDriveAuthURL(clientID, tenantID, redirectURI, authBaseURL string) string {
	if tenantID == "" {
		tenantID = "common"
	}
	if authBaseURL == "" {
		authBaseURL = DefaultOneDriveAuthBase
	}
	authBaseURL = strings.TrimRight(authBaseURL, "/")
	q := url.Values{}
	q.Set("client_id", clientID)
	q.Set("response_type", "code")
	q.Set("redirect_uri", redirectURI)
	q.Set("response_mode", "query")
	q.Set("scope", "Files.ReadWrite offline_access")
	return fmt.Sprintf("%s/%s/oauth2/v2.0/authorize?%s", authBaseURL, url.PathEscape(tenantID), q.Encode())
}

// ExchangeOneDriveCode exchanges an authorization code for a refresh_token.
func ExchangeOneDriveCode(ctx context.Context, clientID, clientSecret, tenantID, redirectURI, code, authBaseURL string) (refreshToken string, err error) {
	if tenantID == "" {
		tenantID = "common"
	}
	if authBaseURL == "" {
		authBaseURL = DefaultOneDriveAuthBase
	}
	authBaseURL = strings.TrimRight(authBaseURL, "/")
	form := url.Values{}
	form.Set("client_id", clientID)
	if clientSecret != "" {
		form.Set("client_secret", clientSecret)
	}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("scope", "Files.ReadWrite offline_access")

	tokenURL := fmt.Sprintf("%s/%s/oauth2/v2.0/token", authBaseURL, url.PathEscape(tenantID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("onedrive oauth exchange HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var res struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(body, &res); err != nil || res.RefreshToken == "" {
		return "", fmt.Errorf("onedrive oauth exchange missing refresh_token: %s", strings.TrimSpace(string(body)))
	}
	return res.RefreshToken, nil
}
