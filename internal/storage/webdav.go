package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

type WebDAVConfig struct {
	URL        string `json:"url"`
	Username   string `json:"username"`
	Password   string `json:"password"`
	Prefix     string `json:"prefix"`
	TimeoutSec int    `json:"timeout_sec"`
}

type WebDAVDriver struct {
	baseURL  *url.URL
	username string
	password string
	prefix   string
	client   *http.Client
}

func NewWebDAVDriver(configJSON []byte) (BackendDriver, error) {
	var cfg WebDAVConfig
	if err := json.Unmarshal(configJSON, &cfg); err != nil {
		return nil, fmt.Errorf("parse webdav config: %w", err)
	}
	rawURL := strings.TrimSpace(cfg.URL)
	if rawURL == "" {
		return nil, errors.New("webdav url is required")
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("invalid webdav url %q", rawURL)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	timeout := 60 * time.Second
	if cfg.TimeoutSec > 0 {
		timeout = time.Duration(cfg.TimeoutSec) * time.Second
	}
	return &WebDAVDriver{
		baseURL:  u,
		username: cfg.Username,
		password: cfg.Password,
		prefix:   cfg.Prefix,
		client:   &http.Client{Timeout: timeout},
	}, nil
}

func (d *WebDAVDriver) Type() string { return "webdav" }

func (d *WebDAVDriver) buildURL(relKey string) string {
	u := *d.baseURL
	segments := strings.Split(strings.TrimLeft(relKey, "/"), "/")
	escaped := make([]string, 0, len(segments))
	for _, seg := range segments {
		if seg != "" {
			escaped = append(escaped, url.PathEscape(seg))
		}
	}
	basePath := strings.TrimRight(u.Path, "/")
	if len(escaped) == 0 {
		u.Path = basePath + "/"
		u.RawPath = ""
		return u.String()
	}
	u.Path = basePath + "/" + strings.Join(escaped, "/")
	// Use RawPath only when escaping matters? Let net/url encode Path cleanly.
	u.RawPath = ""
	return u.String()
}

func (d *WebDAVDriver) newRequest(ctx context.Context, method, targetURL string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, targetURL, body)
	if err != nil {
		return nil, err
	}
	if d.username != "" || d.password != "" {
		req.SetBasicAuth(d.username, d.password)
	}
	return req, nil
}

func (d *WebDAVDriver) mkcolAll(ctx context.Context, relKey string) error {
	dir := path.Dir(relKey)
	if dir == "." || dir == "/" || dir == "" {
		return nil
	}
	parts := strings.Split(strings.Trim(dir, "/"), "/")
	cur := ""
	for _, p := range parts {
		if p == "" {
			continue
		}
		if cur == "" {
			cur = p
		} else {
			cur += "/" + p
		}
		req, err := d.newRequest(ctx, "MKCOL", d.buildURL(cur), nil)
		if err != nil {
			return err
		}
		resp, err := d.client.Do(req)
		if err != nil {
			return err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		// 201 Created, 405 Method Not Allowed (already exists), 301/200/409 ignored lazily if parent exists.
		if resp.StatusCode >= 200 && resp.StatusCode < 300 || resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusMovedPermanently {
			continue
		}
		if resp.StatusCode >= 400 && resp.StatusCode != http.StatusConflict {
			return fmt.Errorf("webdav MKCOL %q returned HTTP %d", cur, resp.StatusCode)
		}
	}
	return nil
}

func (d *WebDAVDriver) Put(ctx context.Context, key string, r io.Reader, size int64) (*PutResult, error) {
	fullKey := joinPrefixKey(d.prefix, key)
	if err := d.mkcolAll(ctx, fullKey); err != nil {
		return nil, err
	}
	req, err := d.newRequest(ctx, http.MethodPut, d.buildURL(fullKey), r)
	if err != nil {
		return nil, err
	}
	if size >= 0 {
		req.ContentLength = size
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("webdav PUT %q: %w", fullKey, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("webdav PUT %q returned HTTP %d: %s", fullKey, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return &PutResult{
		RemoteRef: fullKey,
		Size:      size,
	}, nil
}

func (d *WebDAVDriver) GetRange(ctx context.Context, key string, remoteRef string, offset int64, length int64) (io.ReadCloser, error) {
	fullKey := remoteRef
	if fullKey == "" {
		fullKey = joinPrefixKey(d.prefix, key)
	}
	req, err := d.newRequest(ctx, http.MethodGet, d.buildURL(fullKey), nil)
	if err != nil {
		return nil, err
	}
	if offset > 0 || length > 0 {
		var rangeVal string
		if length > 0 {
			rangeVal = fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)
		} else {
			rangeVal = fmt.Sprintf("bytes=%d-", offset)
		}
		req.Header.Set("Range", rangeVal)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("webdav GET %q: %w", fullKey, err)
	}
	if resp.StatusCode == http.StatusPartialContent {
		return resp.Body, nil
	}
	if resp.StatusCode == http.StatusOK {
		// Fallback when remote WebDAV ignores Range header: discard offset bytes and cap to length.
		if offset > 0 {
			if _, err := io.CopyN(io.Discard, resp.Body, offset); err != nil {
				resp.Body.Close()
				return nil, fmt.Errorf("webdav discard offset %d for %q: %w", offset, fullKey, err)
			}
		}
		if length > 0 {
			return &limitReadCloser{r: io.LimitReader(resp.Body, length), c: resp.Body}, nil
		}
		return resp.Body, nil
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	resp.Body.Close()
	return nil, fmt.Errorf("webdav GET %q returned HTTP %d: %s", fullKey, resp.StatusCode, strings.TrimSpace(string(b)))
}

func (d *WebDAVDriver) Delete(ctx context.Context, key string, remoteRef string) error {
	fullKey := remoteRef
	if fullKey == "" {
		fullKey = joinPrefixKey(d.prefix, key)
	}
	req, err := d.newRequest(ctx, http.MethodDelete, d.buildURL(fullKey), nil)
	if err != nil {
		return err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return nil
	}
	return fmt.Errorf("webdav DELETE %q returned HTTP %d", fullKey, resp.StatusCode)
}

func (d *WebDAVDriver) Stat(ctx context.Context, key string, remoteRef string) (int64, error) {
	fullKey := remoteRef
	if fullKey == "" {
		fullKey = joinPrefixKey(d.prefix, key)
	}
	req, err := d.newRequest(ctx, http.MethodHead, d.buildURL(fullKey), nil)
	if err != nil {
		return 0, err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("webdav HEAD %q returned HTTP %d", fullKey, resp.StatusCode)
	}
	return resp.ContentLength, nil
}

func (d *WebDAVDriver) TestConnection(ctx context.Context) error {
	req, err := d.newRequest(ctx, "PROPFIND", d.buildURL(""), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Depth", "0")
	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("webdav PROPFIND failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusMultiStatus || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return nil
	}
	// Fallback to OPTIONS if PROPFIND is restricted.
	req2, err := d.newRequest(ctx, http.MethodOptions, d.buildURL(""), nil)
	if err != nil {
		return err
	}
	resp2, err := d.client.Do(req2)
	if err != nil {
		return fmt.Errorf("webdav OPTIONS failed: %w", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode >= 200 && resp2.StatusCode < 300 {
		return nil
	}
	return fmt.Errorf("webdav test failed: PROPFIND HTTP %d, OPTIONS HTTP %d", resp.StatusCode, resp2.StatusCode)
}

func (d *WebDAVDriver) Close() error { return nil }
