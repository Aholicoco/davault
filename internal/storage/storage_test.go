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

	"golang.org/x/net/webdav"
)

func runDriverContractTests(t *testing.T, d BackendDriver) {
	t.Helper()
	ctx := context.Background()

	if err := d.TestConnection(ctx); err != nil {
		t.Fatalf("TestConnection: %v", err)
	}
	payload := []byte("0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ")
	res, err := d.Put(ctx, "packs/sub/test-pack.dvp", bytes.NewReader(payload), int64(len(payload)))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if res.Size != int64(len(payload)) {
		t.Fatalf("Put size=%d want=%d", res.Size, len(payload))
	}

	st, err := d.Stat(ctx, "packs/sub/test-pack.dvp", res.RemoteRef)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if st != int64(len(payload)) {
		t.Fatalf("Stat=%d want=%d", st, len(payload))
	}

	// Middle slice read
	rc, err := d.GetRange(ctx, "packs/sub/test-pack.dvp", res.RemoteRef, 10, 12)
	if err != nil {
		t.Fatalf("GetRange middle: %v", err)
	}
	slice, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		t.Fatalf("ReadAll middle: %v", err)
	}
	if string(slice) != "abcdefghijkl" {
		t.Fatalf("got slice %q, want %q", string(slice), "abcdefghijkl")
	}

	// Read to EOF from offset
	rc, err = d.GetRange(ctx, "packs/sub/test-pack.dvp", res.RemoteRef, 52, 0)
	if err != nil {
		t.Fatalf("GetRange tail: %v", err)
	}
	tail, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		t.Fatalf("ReadAll tail: %v", err)
	}
	if string(tail) != "QRSTUVWXYZ" {
		t.Fatalf("got tail %q, want %q", string(tail), "QRSTUVWXYZ")
	}

	if err := d.Delete(ctx, "packs/sub/test-pack.dvp", res.RemoteRef); err != nil {
		t.Fatalf("Delete: %v", err)
	}
}

func TestLocalFSDriver(t *testing.T) {
	cfg, _ := json.Marshal(LocalFSConfig{RootDir: t.TempDir()})
	d, err := NewLocalFSDriver(cfg)
	if err != nil {
		t.Fatalf("NewLocalFSDriver: %v", err)
	}
	runDriverContractTests(t, d)

	// Ensure path traversal is rejected.
	if _, err := d.Put(context.Background(), "../../escape.txt", bytes.NewReader([]byte("x")), 1); err == nil {
		t.Fatalf("expected path traversal rejection")
	}
}

func TestWebDAVDriverAnd200Fallback(t *testing.T) {
	davHandler := &webdav.Handler{
		FileSystem: webdav.NewMemFS(),
		LockSystem: webdav.NewMemLS(),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "u" || p != "p" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		davHandler.ServeHTTP(w, r)
	}))
	defer srv.Close()

	cfg, _ := json.Marshal(WebDAVConfig{
		URL:      srv.URL,
		Username: "u",
		Password: "p",
		Prefix:   "davault",
	})
	d, err := NewWebDAVDriver(cfg)
	if err != nil {
		t.Fatalf("NewWebDAVDriver: %v", err)
	}
	runDriverContractTests(t, d)

	// Verify 200 OK fallback (server ignores Range header) still slices accurately.
	full := []byte("HEADER_0123456789_FOOTER")
	srvNoRange := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusCreated)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(full)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(full)
	}))
	defer srvNoRange.Close()

	cfg2, _ := json.Marshal(WebDAVConfig{URL: srvNoRange.URL})
	d2, _ := NewWebDAVDriver(cfg2)
	rc, err := d2.GetRange(context.Background(), "a.bin", "a.bin", 7, 10)
	if err != nil {
		t.Fatalf("GetRange 200 fallback: %v", err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != "0123456789" {
		t.Fatalf("200 fallback got %q, want 0123456789", string(got))
	}
}

func TestS3DriverWithMockServer(t *testing.T) {
	var mu sync.Mutex
	objs := make(map[string][]byte)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		trimmed := strings.TrimPrefix(r.URL.Path, "/")
		parts := strings.SplitN(trimmed, "/", 2)
		if parts[0] != "mybucket" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if len(parts) == 1 || parts[1] == "" {
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		key := parts[1]
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			data, _ := io.ReadAll(r.Body)
			objs[key] = data
			w.Header().Set("ETag", `"mock-etag"`)
			w.WriteHeader(http.StatusOK)
		case http.MethodHead:
			data, ok := objs[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			data, ok := objs[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			rng := r.Header.Get("Range")
			if strings.HasPrefix(rng, "bytes=") {
				spec := strings.TrimPrefix(rng, "bytes=")
				bounds := strings.SplitN(spec, "-", 2)
				start, _ := strconv.Atoi(bounds[0])
				end := len(data) - 1
				if bounds[1] != "" {
					end, _ = strconv.Atoi(bounds[1])
				}
				if end >= len(data) {
					end = len(data) - 1
				}
				slice := data[start : end+1]
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
				w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(slice)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
		case http.MethodDelete:
			delete(objs, key)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	cfg, _ := json.Marshal(S3Config{
		Endpoint:        srv.URL,
		Region:          "us-east-1",
		Bucket:          "mybucket",
		Prefix:          "davault",
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "SECRETEXAMPLE",
		ForcePathStyle:  true,
	})
	d, err := NewS3Driver(cfg)
	if err != nil {
		t.Fatalf("NewS3Driver: %v", err)
	}
	runDriverContractTests(t, d)
}

func TestMaskAndMergeSecrets(t *testing.T) {
	orig := []byte(`{"endpoint":"https://s3.example.com","bucket":"b","secret_access_key":"super-secret"}`)
	masked, err := MaskConfig("s3", orig)
	if err != nil {
		t.Fatalf("MaskConfig: %v", err)
	}
	if masked["secret_access_key"] != MaskedSecret {
		t.Fatalf("expected masked secret, got %v", masked["secret_access_key"])
	}
	incoming := []byte(`{"endpoint":"https://s3-2.example.com","bucket":"b","secret_access_key":"` + MaskedSecret + `"}`)
	merged, err := MergeSecrets("s3", orig, incoming)
	if err != nil {
		t.Fatalf("MergeSecrets: %v", err)
	}
	var out S3Config
	_ = json.Unmarshal(merged, &out)
	if out.SecretAccessKey != "super-secret" || out.Endpoint != "https://s3-2.example.com" {
		t.Fatalf("unexpected merged config: %+v", out)
	}
}
