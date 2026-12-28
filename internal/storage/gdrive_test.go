package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func generateTestServiceAccountJSON(t *testing.T, tokenURI string) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
	raw, _ := json.Marshal(map[string]string{
		"client_email": "test@example.iam.gserviceaccount.com",
		"private_key":  string(pemBytes),
		"token_uri":    tokenURI,
	})
	return string(raw)
}

func TestGDriveDriverOAuthAndServiceAccount(t *testing.T) {
	type driveNode struct {
		ID       string
		Name     string
		MimeType string
		ParentID string
		Data     []byte
	}
	var mu sync.Mutex
	nodes := make(map[string]*driveNode)
	sessions := make(map[string]struct {
		ID       string
		Name     string
		ParentID string
	})
	nextID := 1
	sawJWTGrant := false

	reName := regexp.MustCompile(`name = '([^']+)'`)
	reParent := regexp.MustCompile(`'([^']+)' in parents`)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/token" {
			_ = r.ParseForm()
			if r.FormValue("grant_type") == "urn:ietf:params:oauth:grant-type:jwt-bearer" {
				if r.FormValue("assertion") == "" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				sawJWTGrant = true
				mu.Unlock()
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "gd-access-ok",
				"expires_in":   3600,
			})
			return
		}
		if strings.HasPrefix(p, "/resumable/") {
			sid := strings.TrimPrefix(p, "/resumable/")
			data, _ := io.ReadAll(r.Body)
			mu.Lock()
			s := sessions[sid]
			id := s.ID
			if id == "" {
				id = fmt.Sprintf("gd_%d", nextID)
				nextID++
			}
			parent := s.ParentID
			if parent == "" && nodes[id] != nil {
				parent = nodes[id].ParentID
			}
			nodes[id] = &driveNode{
				ID:       id,
				Name:     s.Name,
				MimeType: "application/octet-stream",
				ParentID: parent,
				Data:     data,
			}
			delete(sessions, sid)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "size": strconv.Itoa(len(data))})
			return
		}

		if r.Header.Get("Authorization") != "Bearer gd-access-ok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		switch {
		case p == "/drive/v3/about":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"user":{"emailAddress":"test@example.com"}}`))
		case p == "/upload/drive/v3/files" || strings.HasPrefix(p, "/upload/drive/v3/files/"):
			var meta map[string]any
			_ = json.NewDecoder(r.Body).Decode(&meta)
			sid := fmt.Sprintf("rs_%d", nextID)
			nextID++
			id := ""
			if strings.HasPrefix(p, "/upload/drive/v3/files/") {
				id = strings.TrimPrefix(p, "/upload/drive/v3/files/")
			}
			parent := ""
			if ps, ok := meta["parents"].([]any); ok && len(ps) > 0 {
				parent = ps[0].(string)
			} else if id == "" {
				parent = "root"
			}
			mu.Lock()
			sessions[sid] = struct {
				ID       string
				Name     string
				ParentID string
			}{ID: id, Name: meta["name"].(string), ParentID: parent}
			mu.Unlock()
			w.Header().Set("Location", srv.URL+"/resumable/"+sid)
			w.WriteHeader(http.StatusOK)
		case p == "/drive/v3/files" && r.Method == http.MethodGet:
			q := r.URL.Query().Get("q")
			nm := reName.FindStringSubmatch(q)
			pr := reParent.FindStringSubmatch(q)
			folderOnly := strings.Contains(q, gdriveFolderMIME)
			var found []map[string]any
			mu.Lock()
			for _, n := range nodes {
				if nm != nil && n.Name != nm[1] {
					continue
				}
				if pr != nil && n.ParentID != pr[1] {
					continue
				}
				if folderOnly && n.MimeType != gdriveFolderMIME {
					continue
				}
				found = append(found, map[string]any{"id": n.ID, "name": n.Name, "mimeType": n.MimeType})
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"files": found})
		case p == "/drive/v3/files" && r.Method == http.MethodPost:
			var meta map[string]any
			_ = json.NewDecoder(r.Body).Decode(&meta)
			mu.Lock()
			id := fmt.Sprintf("fld_%d", nextID)
			nextID++
			parent := "root"
			if ps, ok := meta["parents"].([]any); ok && len(ps) > 0 {
				parent = ps[0].(string)
			}
			nodes[id] = &driveNode{ID: id, Name: meta["name"].(string), MimeType: gdriveFolderMIME, ParentID: parent}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
		case strings.HasPrefix(p, "/drive/v3/files/"):
			id := strings.TrimPrefix(p, "/drive/v3/files/")
			mu.Lock()
			n, ok := nodes[id]
			if r.Method == http.MethodDelete {
				delete(nodes, id)
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
				return
			}
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if r.URL.Query().Get("alt") == "media" {
				rng := r.Header.Get("Range")
				if strings.HasPrefix(rng, "bytes=") {
					parts := strings.SplitN(strings.TrimPrefix(rng, "bytes="), "-", 2)
					start, _ := strconv.Atoi(parts[0])
					end := len(n.Data) - 1
					if parts[1] != "" {
						end, _ = strconv.Atoi(parts[1])
					}
					if end >= len(n.Data) {
						end = len(n.Data) - 1
					}
					w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(n.Data)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(n.Data[start : end+1])
					return
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(n.Data)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": n.ID, "size": strconv.Itoa(len(n.Data))})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// 1. Service Account JWT flow
	saJSON := generateTestServiceAccountJSON(t, srv.URL+"/token")
	cfgSA, _ := json.Marshal(GDriveConfig{
		ServiceAccountJSON: saJSON,
		Prefix:             "davault",
		TokenURL:           srv.URL + "/token",
		APIBaseURL:         srv.URL,
	})
	dSA, err := NewGDriveDriver(cfgSA)
	if err != nil {
		t.Fatalf("NewGDriveDriver SA: %v", err)
	}
	ctx := context.Background()
	if err := dSA.TestConnection(ctx); err != nil {
		t.Fatalf("TestConnection SA: %v", err)
	}
	if !sawJWTGrant {
		t.Fatalf("expected JWT bearer grant request")
	}

	// 2. OAuth2 flow + folder creation + resumable upload/overwrite + Range + manifest path lookup
	cfgOAuth, _ := json.Marshal(GDriveConfig{
		ClientID:     "gd-cid",
		ClientSecret: "gd-sec",
		RefreshToken: "gd-rt",
		Prefix:       "davault",
		TokenURL:     srv.URL + "/token",
		APIBaseURL:   srv.URL,
	})
	d, err := NewGDriveDriver(cfgOAuth)
	if err != nil {
		t.Fatalf("NewGDriveDriver OAuth: %v", err)
	}
	v1 := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	res1, err := d.Put(ctx, "packs/p1.dvp", bytes.NewReader(v1), int64(len(v1)))
	if err != nil {
		t.Fatalf("Put v1: %v", err)
	}
	rc, err := d.GetRange(ctx, "packs/p1.dvp", res1.RemoteRef, 10, 6)
	if err != nil {
		t.Fatalf("GetRange: %v", err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != "abcdef" {
		t.Fatalf("Range got %q want abcdef", got)
	}

	// Overwrite same key (e.g. manifest) keeps single file ID updated in place.
	v2 := []byte("UPDATED_MANIFEST_V2_PAYLOAD")
	res2, err := d.Put(ctx, "manifests/latest.dvman", bytes.NewReader(v2), int64(len(v2)))
	if err != nil {
		t.Fatalf("Put manifest v1: %v", err)
	}
	v3 := []byte("UPDATED_MANIFEST_V3_OVERWRITTEN")
	res3, err := d.Put(ctx, "manifests/latest.dvman", bytes.NewReader(v3), int64(len(v3)))
	if err != nil {
		t.Fatalf("Put manifest v2: %v", err)
	}
	if res2.RemoteRef != res3.RemoteRef {
		t.Fatalf("expected overwrite to reuse file_id, got %s vs %s", res2.RemoteRef, res3.RemoteRef)
	}

	// Bare-metal lookup by path with empty remoteRef
	rc, err = d.GetRange(ctx, "manifests/latest.dvman", "", 0, 0)
	if err != nil {
		t.Fatalf("GetRange manifest by path: %v", err)
	}
	gm, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(gm, v3) {
		t.Fatalf("manifest lookup got %q want %q", gm, v3)
	}

	st, err := d.Stat(ctx, "packs/p1.dvp", res1.RemoteRef)
	if err != nil || st != int64(len(v1)) {
		t.Fatalf("Stat got %d want %d err=%v", st, len(v1), err)
	}
	if err := d.Delete(ctx, "packs/p1.dvp", res1.RemoteRef); err != nil {
		t.Fatalf("Delete: %v", err)
	}
}
