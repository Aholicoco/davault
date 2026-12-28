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

func TestOneDriveDriver(t *testing.T) {
	var mu sync.Mutex
	items := make(map[string][]byte)
	pathToID := make(map[string]string)
	nextID := 1
	uploadBuf := make(map[string][]byte)
	uploadPath := make(map[string]string)
	cdnSawAuth := false

	// Separate host for redirected download content to verify Authorization stripping.
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			mu.Lock()
			cdnSawAuth = true
			mu.Unlock()
		}
		id := strings.TrimPrefix(r.URL.Path, "/dl/")
		mu.Lock()
		data := items[id]
		mu.Unlock()
		rng := r.Header.Get("Range")
		if strings.HasPrefix(rng, "bytes=") {
			parts := strings.SplitN(strings.TrimPrefix(rng, "bytes="), "-", 2)
			start, _ := strconv.Atoi(parts[0])
			end := len(data) - 1
			if parts[1] != "" {
				end, _ = strconv.Atoi(parts[1])
			}
			if end >= len(data) {
				end = len(data) - 1
			}
			slice := data[start : end+1]
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(slice)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}))
	defer cdnSrv.Close()

	var graphSrv *httptest.Server
	graphSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if strings.HasSuffix(p, "/oauth2/v2.0/token") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "od-access-1",
				"refresh_token": "od-refresh-rotated",
				"expires_in":    3600,
			})
			return
		}
		if strings.HasPrefix(p, "/upload-session/") {
			if r.Header.Get("Authorization") != "" {
				t.Errorf("upload session PUT must not send Authorization header")
			}
			sid := strings.TrimPrefix(p, "/upload-session/")
			cr := r.Header.Get("Content-Range") // bytes start-end/total
			spec := strings.TrimPrefix(cr, "bytes ")
			slash := strings.SplitN(spec, "/", 2)
			total, _ := strconv.Atoi(slash[1])
			rng := strings.SplitN(slash[0], "-", 2)
			start, _ := strconv.Atoi(rng[0])
			end, _ := strconv.Atoi(rng[1])
			chunk, _ := io.ReadAll(r.Body)

			mu.Lock()
			if uploadBuf[sid] == nil {
				uploadBuf[sid] = make([]byte, total)
			}
			copy(uploadBuf[sid][start:end+1], chunk)
			done := end+1 == total
			if done {
				fp := uploadPath[sid]
				id := fmt.Sprintf("od_%d", nextID)
				nextID++
				items[id] = uploadBuf[sid]
				pathToID[fp] = id
				delete(uploadBuf, sid)
				mu.Unlock()
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "size": total})
				return
			}
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"nextExpectedRanges": []string{fmt.Sprintf("%d-", end+1)}})
			return
		}

		if r.Header.Get("Authorization") != "Bearer od-access-1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		if p == "/me/drive" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"drive1"}`))
			return
		}
		if strings.Contains(p, ":/createUploadSession") {
			fp := strings.TrimPrefix(p, "/me/drive/root:/")
			fp = strings.TrimSuffix(fp, ":/createUploadSession")
			sid := fmt.Sprintf("sess_%d", nextID)
			mu.Lock()
			uploadPath[sid] = fp
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"uploadUrl": graphSrv.URL + "/upload-session/" + sid})
			return
		}
		if strings.HasPrefix(p, "/me/drive/root:/") && strings.HasSuffix(p, ":/content") {
			fp := strings.TrimSuffix(strings.TrimPrefix(p, "/me/drive/root:/"), ":/content")
			if r.Method == http.MethodPut {
				data, _ := io.ReadAll(r.Body)
				mu.Lock()
				id, ok := pathToID[fp]
				if !ok {
					id = fmt.Sprintf("od_%d", nextID)
					nextID++
					pathToID[fp] = id
				}
				items[id] = data
				mu.Unlock()
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "size": len(data)})
				return
			}
			mu.Lock()
			id := pathToID[fp]
			mu.Unlock()
			http.Redirect(w, r, cdnSrv.URL+"/dl/"+id, http.StatusFound)
			return
		}
		if strings.HasPrefix(p, "/me/drive/items/") {
			rest := strings.TrimPrefix(p, "/me/drive/items/")
			if strings.HasSuffix(rest, "/content") {
				id := strings.TrimSuffix(rest, "/content")
				http.Redirect(w, r, cdnSrv.URL+"/dl/"+id, http.StatusFound)
				return
			}
			id := rest
			mu.Lock()
			data, ok := items[id]
			if r.Method == http.MethodDelete {
				delete(items, id)
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
				return
			}
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "size": len(data)})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer graphSrv.Close()

	cfg, _ := json.Marshal(OneDriveConfig{
		ClientID:     "cid",
		ClientSecret: "csec",
		RefreshToken: "od-refresh-initial",
		Prefix:       "davault",
		AuthBaseURL:  graphSrv.URL,
		GraphBaseURL: graphSrv.URL,
		SimpleLimit:  320 * 1024, // force upload session for > 320KiB
	})
	drv, err := NewOneDriveDriver(cfg)
	if err != nil {
		t.Fatalf("NewOneDriveDriver: %v", err)
	}
	var rotated string
	drv.(ConfigPersistable).SetOnConfigUpdate(func(updated []byte) {
		var c OneDriveConfig
		_ = json.Unmarshal(updated, &c)
		rotated = c.RefreshToken
	})

	ctx := context.Background()
	if err := drv.TestConnection(ctx); err != nil {
		t.Fatalf("TestConnection: %v", err)
	}
	if rotated != "od-refresh-rotated" {
		t.Fatalf("expected rotated refresh_token persisted, got %q", rotated)
	}

	// Simple upload
	small := []byte("hello onedrive simple upload payload")
	sRes, err := drv.Put(ctx, "packs/small.dvp", bytes.NewReader(small), int64(len(small)))
	if err != nil {
		t.Fatalf("simple Put: %v", err)
	}
	rc, err := drv.GetRange(ctx, "packs/small.dvp", sRes.RemoteRef, 6, 8)
	if err != nil {
		t.Fatalf("GetRange simple: %v", err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != "onedrive" {
		t.Fatalf("simple Range got %q want onedrive", got)
	}
	if cdnSawAuth {
		t.Fatalf("Authorization header leaked to redirected CDN host!")
	}

	// Path-based GetRange (manifest bare-metal style with empty remoteRef)
	rc, err = drv.GetRange(ctx, "packs/small.dvp", "", 0, 5)
	if err != nil {
		t.Fatalf("GetRange by path: %v", err)
	}
	head, _ := io.ReadAll(rc)
	rc.Close()
	if string(head) != "hello" {
		t.Fatalf("path Range got %q want hello", head)
	}

	// Chunked upload session (> 320 KiB)
	big := bytes.Repeat([]byte("0123456789ABCDEF"), 30*1024) // 480 KiB
	bRes, err := drv.Put(ctx, "chunks/big.enc", bytes.NewReader(big), int64(len(big)))
	if err != nil {
		t.Fatalf("session Put: %v", err)
	}
	st, err := drv.Stat(ctx, "chunks/big.enc", bRes.RemoteRef)
	if err != nil || st != int64(len(big)) {
		t.Fatalf("Stat got %d want %d err=%v", st, len(big), err)
	}
	rc, err = drv.GetRange(ctx, "chunks/big.enc", bRes.RemoteRef, 400000, 16)
	if err != nil {
		t.Fatalf("GetRange big: %v", err)
	}
	slice, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(slice, big[400000:400016]) {
		t.Fatalf("big slice mismatch")
	}

	if err := drv.Delete(ctx, "chunks/big.enc", bRes.RemoteRef); err != nil {
		t.Fatalf("Delete: %v", err)
	}
}
