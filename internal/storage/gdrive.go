package storage

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultGDriveTokenURL = "https://oauth2.googleapis.com/token"
	DefaultGDriveAPIBase  = "https://www.googleapis.com"
	gdriveFolderMIME      = "application/vnd.google-apps.folder"
)

type GDriveConfig struct {
	ClientID           string `json:"client_id"`
	ClientSecret       string `json:"client_secret"`
	RefreshToken       string `json:"refresh_token"`
	ServiceAccountJSON string `json:"service_account_json"`
	RootFolderID       string `json:"root_folder_id"`
	Prefix             string `json:"prefix"`
	TokenURL           string `json:"token_url"`
	APIBaseURL         string `json:"api_base_url"`
}

type gdriveRef struct {
	FileID string `json:"file_id"`
}

type gdriveServiceAccount struct {
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
	TokenURI    string `json:"token_uri"`
}

type GDriveDriver struct {
	mu          sync.Mutex
	cfg         GDriveConfig
	sa          *gdriveServiceAccount
	saKey       *rsa.PrivateKey
	accessToken string
	expiresAt   time.Time
	folderCache map[string]string // "parentID/name" -> folderID
	client      *http.Client
}

func NewGDriveDriver(configJSON []byte) (BackendDriver, error) {
	var cfg GDriveConfig
	if err := json.Unmarshal(configJSON, &cfg); err != nil {
		return nil, fmt.Errorf("parse gdrive config: %w", err)
	}
	if strings.TrimSpace(cfg.RootFolderID) == "" {
		cfg.RootFolderID = "root"
	}
	if strings.TrimSpace(cfg.TokenURL) == "" {
		cfg.TokenURL = DefaultGDriveTokenURL
	}
	if strings.TrimSpace(cfg.APIBaseURL) == "" {
		cfg.APIBaseURL = DefaultGDriveAPIBase
	}
	cfg.APIBaseURL = strings.TrimRight(cfg.APIBaseURL, "/")

	d := &GDriveDriver{
		cfg:         cfg,
		folderCache: make(map[string]string),
		client:      &http.Client{Timeout: 120 * time.Second},
	}

	if strings.TrimSpace(cfg.ServiceAccountJSON) != "" {
		var sa gdriveServiceAccount
		if err := json.Unmarshal([]byte(cfg.ServiceAccountJSON), &sa); err != nil {
			return nil, fmt.Errorf("parse gdrive service_account_json: %w", err)
		}
		if sa.ClientEmail == "" || sa.PrivateKey == "" {
			return nil, errors.New("gdrive service_account_json requires client_email and private_key")
		}
		rsaKey, err := parseRSAPrivateKeyPEM(sa.PrivateKey)
		if err != nil {
			return nil, fmt.Errorf("parse gdrive service account private key: %w", err)
		}
		d.sa = &sa
		d.saKey = rsaKey
	} else if strings.TrimSpace(cfg.ClientID) == "" || strings.TrimSpace(cfg.RefreshToken) == "" {
		return nil, errors.New("gdrive requires either service_account_json or (client_id + refresh_token)")
	}
	return d, nil
}

func parseRSAPrivateKeyPEM(pemStr string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return nil, errors.New("invalid PEM private key")
	}
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rk, ok := k.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("PKCS8 key is not RSA")
		}
		return rk, nil
	}
	return x509.ParsePKCS1PrivateKey(block.Bytes)
}

func (d *GDriveDriver) Type() string { return "gdrive" }

func (d *GDriveDriver) buildServiceAccountJWT(tokenURL string) (string, error) {
	now := time.Now().Unix()
	headerJSON, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claimJSON, _ := json.Marshal(map[string]any{
		"iss":   d.sa.ClientEmail,
		"scope": "https://www.googleapis.com/auth/drive",
		"aud":   tokenURL,
		"iat":   now,
		"exp":   now + 3600,
	})
	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(claimJSON)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, d.saKey, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func (d *GDriveDriver) getAccessToken(ctx context.Context) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.accessToken != "" && time.Now().Before(d.expiresAt.Add(-60*time.Second)) {
		return d.accessToken, nil
	}

	tokenURL := d.cfg.TokenURL
	form := url.Values{}
	if d.sa != nil {
		if d.cfg.TokenURL == DefaultGDriveTokenURL && d.sa.TokenURI != "" {
			tokenURL = d.sa.TokenURI
		}
		assertion, err := d.buildServiceAccountJWT(tokenURL)
		if err != nil {
			return "", fmt.Errorf("sign gdrive jwt: %w", err)
		}
		form.Set("grant_type", "urn:ietf:params:oauth:grant-type:jwt-bearer")
		form.Set("assertion", assertion)
	} else {
		form.Set("grant_type", "refresh_token")
		form.Set("client_id", d.cfg.ClientID)
		if d.cfg.ClientSecret != "" {
			form.Set("client_secret", d.cfg.ClientSecret)
		}
		form.Set("refresh_token", d.cfg.RefreshToken)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := d.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("gdrive token request: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("gdrive token HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tok); err != nil || tok.AccessToken == "" {
		return "", fmt.Errorf("gdrive invalid token response: %s", strings.TrimSpace(string(body)))
	}
	if tok.ExpiresIn <= 0 {
		tok.ExpiresIn = 3600
	}
	d.accessToken = tok.AccessToken
	d.expiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second)
	return d.accessToken, nil
}

func escapeDriveQuery(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	return strings.ReplaceAll(s, `'`, `\'`)
}

func (d *GDriveDriver) findItem(ctx context.Context, token, parentID, name string, folderOnly bool) (string, error) {
	q := fmt.Sprintf("name = '%s' and '%s' in parents and trashed = false", escapeDriveQuery(name), escapeDriveQuery(parentID))
	if folderOnly {
		q += fmt.Sprintf(" and mimeType = '%s'", gdriveFolderMIME)
	}
	u := fmt.Sprintf("%s/drive/v3/files?q=%s&fields=files(id,name,mimeType)&pageSize=10", d.cfg.APIBaseURL, url.QueryEscape(q))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := d.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("gdrive findItem HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var res struct {
		Files []struct {
			ID string `json:"id"`
		} `json:"files"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return "", err
	}
	if len(res.Files) == 0 {
		return "", nil
	}
	return res.Files[0].ID, nil
}

func (d *GDriveDriver) createFolder(ctx context.Context, token, parentID, name string) (string, error) {
	metaBody, _ := json.Marshal(map[string]any{
		"name":     name,
		"mimeType": gdriveFolderMIME,
		"parents":  []string{parentID},
	})
	u := fmt.Sprintf("%s/drive/v3/files?fields=id", d.cfg.APIBaseURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(metaBody))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("gdrive createFolder HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var res struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &res); err != nil || res.ID == "" {
		return "", fmt.Errorf("gdrive createFolder missing id: %s", string(body))
	}
	return res.ID, nil
}

func (d *GDriveDriver) ensureFolderPath(ctx context.Context, token string, dirParts []string) (string, error) {
	parentID := d.cfg.RootFolderID
	for _, seg := range dirParts {
		if seg == "" || seg == "." {
			continue
		}
		cacheKey := parentID + "/" + seg
		d.mu.Lock()
		cached, ok := d.folderCache[cacheKey]
		d.mu.Unlock()
		if ok {
			parentID = cached
			continue
		}
		id, err := d.findItem(ctx, token, parentID, seg, true)
		if err != nil {
			return "", err
		}
		if id == "" {
			id, err = d.createFolder(ctx, token, parentID, seg)
			if err != nil {
				return "", err
			}
		}
		d.mu.Lock()
		d.folderCache[cacheKey] = id
		d.mu.Unlock()
		parentID = id
	}
	return parentID, nil
}

func (d *GDriveDriver) resolveFileIDByPath(ctx context.Context, token, fullPath string) (string, error) {
	dir := path.Dir(fullPath)
	base := path.Base(fullPath)
	var parts []string
	if dir != "." && dir != "/" {
		parts = strings.Split(strings.Trim(dir, "/"), "/")
	}
	parentID := d.cfg.RootFolderID
	for _, seg := range parts {
		if seg == "" {
			continue
		}
		id, err := d.findItem(ctx, token, parentID, seg, true)
		if err != nil {
			return "", err
		}
		if id == "" {
			return "", fmt.Errorf("gdrive folder %q not found", seg)
		}
		parentID = id
	}
	fileID, err := d.findItem(ctx, token, parentID, base, false)
	if err != nil {
		return "", err
	}
	if fileID == "" {
		return "", fmt.Errorf("gdrive file %q not found", fullPath)
	}
	return fileID, nil
}

func (d *GDriveDriver) Put(ctx context.Context, key string, r io.Reader, size int64) (*PutResult, error) {
	token, err := d.getAccessToken(ctx)
	if err != nil {
		return nil, err
	}
	fullPath := joinPrefixKey(d.cfg.Prefix, key)
	dir := path.Dir(fullPath)
	base := path.Base(fullPath)
	var dirParts []string
	if dir != "." && dir != "/" {
		dirParts = strings.Split(strings.Trim(dir, "/"), "/")
	}
	parentID, err := d.ensureFolderPath(ctx, token, dirParts)
	if err != nil {
		return nil, err
	}

	existingID, err := d.findItem(ctx, token, parentID, base, false)
	if err != nil {
		return nil, err
	}

	var initMethod, initURL string
	var meta map[string]any
	if existingID != "" {
		initMethod = http.MethodPatch
		initURL = fmt.Sprintf("%s/upload/drive/v3/files/%s?uploadType=resumable&fields=id,size", d.cfg.APIBaseURL, url.PathEscape(existingID))
		meta = map[string]any{"name": base}
	} else {
		initMethod = http.MethodPost
		initURL = fmt.Sprintf("%s/upload/drive/v3/files?uploadType=resumable&fields=id,size", d.cfg.APIBaseURL)
		meta = map[string]any{"name": base, "parents": []string{parentID}}
	}
	metaJSON, _ := json.Marshal(meta)

	initReq, err := http.NewRequestWithContext(ctx, initMethod, initURL, bytes.NewReader(metaJSON))
	if err != nil {
		return nil, err
	}
	initReq.Header.Set("Authorization", "Bearer "+token)
	initReq.Header.Set("Content-Type", "application/json; charset=UTF-8")
	if size >= 0 {
		initReq.Header.Set("X-Upload-Content-Length", strconv.FormatInt(size, 10))
	}
	initReq.Header.Set("X-Upload-Content-Type", "application/octet-stream")

	initResp, err := d.client.Do(initReq)
	if err != nil {
		return nil, fmt.Errorf("gdrive resumable init: %w", err)
	}
	iBody, _ := io.ReadAll(initResp.Body)
	initResp.Body.Close()
	if initResp.StatusCode < 200 || initResp.StatusCode >= 300 {
		return nil, fmt.Errorf("gdrive resumable init HTTP %d: %s", initResp.StatusCode, strings.TrimSpace(string(iBody)))
	}
	uploadURL := initResp.Header.Get("Location")
	if uploadURL == "" {
		return nil, errors.New("gdrive resumable init missing Location header")
	}

	// Send content directly to the resumable session URL.
	putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, r)
	if err != nil {
		return nil, err
	}
	putReq.Header.Set("Content-Type", "application/octet-stream")
	if size >= 0 {
		putReq.ContentLength = size
	}
	putResp, err := d.client.Do(putReq)
	if err != nil {
		return nil, fmt.Errorf("gdrive resumable PUT: %w", err)
	}
	defer putResp.Body.Close()
	pBody, _ := io.ReadAll(putResp.Body)
	if putResp.StatusCode < 200 || putResp.StatusCode >= 300 {
		return nil, fmt.Errorf("gdrive resumable PUT HTTP %d: %s", putResp.StatusCode, strings.TrimSpace(string(pBody)))
	}
	var res struct {
		ID   string `json:"id"`
		Size string `json:"size"`
	}
	if err := json.Unmarshal(pBody, &res); err != nil || res.ID == "" {
		return nil, fmt.Errorf("gdrive upload missing file id: %s", string(pBody))
	}
	sz := size
	if parsed, err := strconv.ParseInt(res.Size, 10, 64); err == nil && parsed > 0 {
		sz = parsed
	}
	ref, _ := json.Marshal(gdriveRef{FileID: res.ID})
	return &PutResult{RemoteRef: string(ref), Size: sz}, nil
}

func (d *GDriveDriver) resolveFileID(ctx context.Context, token, key, remoteRef string) (string, error) {
	if strings.HasPrefix(strings.TrimSpace(remoteRef), "{") {
		var ref gdriveRef
		if err := json.Unmarshal([]byte(remoteRef), &ref); err == nil && ref.FileID != "" {
			return ref.FileID, nil
		}
	}
	if remoteRef != "" && !strings.Contains(remoteRef, "/") {
		return remoteRef, nil
	}
	return d.resolveFileIDByPath(ctx, token, joinPrefixKey(d.cfg.Prefix, key))
}

func (d *GDriveDriver) GetRange(ctx context.Context, key string, remoteRef string, offset int64, length int64) (io.ReadCloser, error) {
	token, err := d.getAccessToken(ctx)
	if err != nil {
		return nil, err
	}
	fileID, err := d.resolveFileID(ctx, token, key, remoteRef)
	if err != nil {
		return nil, err
	}
	u := fmt.Sprintf("%s/drive/v3/files/%s?alt=media", d.cfg.APIBaseURL, url.PathEscape(fileID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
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
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gdrive GET %q: %w", fileID, err)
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
	return nil, fmt.Errorf("gdrive GET HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
}

func (d *GDriveDriver) Delete(ctx context.Context, key string, remoteRef string) error {
	token, err := d.getAccessToken(ctx)
	if err != nil {
		return err
	}
	fileID, err := d.resolveFileID(ctx, token, key, remoteRef)
	if err != nil {
		return nil
	}
	u := fmt.Sprintf("%s/drive/v3/files/%s", d.cfg.APIBaseURL, url.PathEscape(fileID))
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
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
	return fmt.Errorf("gdrive DELETE HTTP %d", resp.StatusCode)
}

func (d *GDriveDriver) Stat(ctx context.Context, key string, remoteRef string) (int64, error) {
	token, err := d.getAccessToken(ctx)
	if err != nil {
		return 0, err
	}
	fileID, err := d.resolveFileID(ctx, token, key, remoteRef)
	if err != nil {
		return 0, err
	}
	u := fmt.Sprintf("%s/drive/v3/files/%s?fields=id,size", d.cfg.APIBaseURL, url.PathEscape(fileID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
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
		return 0, fmt.Errorf("gdrive Stat HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var res struct {
		Size string `json:"size"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return 0, err
	}
	sz, _ := strconv.ParseInt(res.Size, 10, 64)
	return sz, nil
}

func (d *GDriveDriver) TestConnection(ctx context.Context) error {
	token, err := d.getAccessToken(ctx)
	if err != nil {
		return err
	}
	u := fmt.Sprintf("%s/drive/v3/about?fields=user", d.cfg.APIBaseURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("gdrive test connection: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("gdrive test HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

func (d *GDriveDriver) Close() error { return nil }

// GDriveAuthURL constructs the OAuth2 authorization URL for Google Drive.
func GDriveAuthURL(clientID, redirectURI string) string {
	q := url.Values{}
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("response_type", "code")
	q.Set("scope", "https://www.googleapis.com/auth/drive.file")
	q.Set("access_type", "offline")
	q.Set("prompt", "consent")
	return "https://accounts.google.com/o/oauth2/v2/auth?" + q.Encode()
}

// ExchangeGDriveCode exchanges an OAuth2 authorization code for a refresh_token.
func ExchangeGDriveCode(ctx context.Context, clientID, clientSecret, redirectURI, code, tokenURL string) (string, error) {
	if tokenURL == "" {
		tokenURL = DefaultGDriveTokenURL
	}
	form := url.Values{}
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	form.Set("redirect_uri", redirectURI)
	form.Set("code", code)
	form.Set("grant_type", "authorization_code")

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
		return "", fmt.Errorf("gdrive oauth exchange HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var res struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(body, &res); err != nil || res.RefreshToken == "" {
		return "", fmt.Errorf("gdrive oauth exchange missing refresh_token: %s", strings.TrimSpace(string(body)))
	}
	return res.RefreshToken, nil
}
