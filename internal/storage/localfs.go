package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

type LocalFSConfig struct {
	RootDir string `json:"root_dir"`
}

type LocalFSDriver struct {
	rootDir string
}

func NewLocalFSDriver(configJSON []byte) (BackendDriver, error) {
	var cfg LocalFSConfig
	if err := json.Unmarshal(configJSON, &cfg); err != nil {
		return nil, fmt.Errorf("parse localfs config: %w", err)
	}
	if strings.TrimSpace(cfg.RootDir) == "" {
		return nil, errors.New("localfs root_dir is required")
	}
	absRoot, err := filepath.Abs(cfg.RootDir)
	if err != nil {
		return nil, fmt.Errorf("resolve root_dir: %w", err)
	}
	if err := os.MkdirAll(absRoot, 0o755); err != nil {
		return nil, fmt.Errorf("create localfs root_dir: %w", err)
	}
	return &LocalFSDriver{rootDir: absRoot}, nil
}

func (d *LocalFSDriver) Type() string { return "localfs" }

func (d *LocalFSDriver) resolve(key string) (string, error) {
	clean := filepath.FromSlash(strings.TrimLeft(strings.ReplaceAll(key, "\\", "/"), "/"))
	full := filepath.Join(d.rootDir, clean)
	rel, err := filepath.Rel(d.rootDir, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("invalid key path %q: escapes root_dir", key)
	}
	return full, nil
}

func (d *LocalFSDriver) Put(ctx context.Context, key string, r io.Reader, size int64) (*PutResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	target, err := d.resolve(key)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return nil, err
	}
	tmpPath := target + ".tmp." + uuid.NewString()
	f, err := os.Create(tmpPath)
	if err != nil {
		return nil, err
	}
	written, copyErr := io.Copy(f, r)
	syncErr := f.Sync()
	closeErr := f.Close()
	if copyErr != nil || syncErr != nil || closeErr != nil {
		_ = os.Remove(tmpPath)
		if copyErr != nil {
			return nil, copyErr
		}
		if syncErr != nil {
			return nil, syncErr
		}
		return nil, closeErr
	}
	if err := os.Rename(tmpPath, target); err != nil {
		_ = os.Remove(tmpPath)
		return nil, err
	}
	return &PutResult{
		RemoteRef: strings.TrimLeft(strings.ReplaceAll(key, "\\", "/"), "/"),
		Size:      written,
	}, nil
}

type limitReadCloser struct {
	r io.Reader
	c io.Closer
}

func (l *limitReadCloser) Read(p []byte) (int, error) { return l.r.Read(p) }
func (l *limitReadCloser) Close() error               { return l.c.Close() }

func (d *LocalFSDriver) GetRange(ctx context.Context, key string, remoteRef string, offset int64, length int64) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ref := remoteRef
	if ref == "" {
		ref = key
	}
	target, err := d.resolve(ref)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(target)
	if err != nil {
		return nil, err
	}
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			f.Close()
			return nil, err
		}
	}
	if length > 0 {
		return &limitReadCloser{r: io.LimitReader(f, length), c: f}, nil
	}
	return f, nil
}

func (d *LocalFSDriver) Delete(ctx context.Context, key string, remoteRef string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ref := remoteRef
	if ref == "" {
		ref = key
	}
	target, err := d.resolve(ref)
	if err != nil {
		return err
	}
	if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (d *LocalFSDriver) Stat(ctx context.Context, key string, remoteRef string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	ref := remoteRef
	if ref == "" {
		ref = key
	}
	target, err := d.resolve(ref)
	if err != nil {
		return 0, err
	}
	fi, err := os.Stat(target)
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

func (d *LocalFSDriver) TestConnection(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.MkdirAll(d.rootDir, 0o755); err != nil {
		return err
	}
	probe := filepath.Join(d.rootDir, ".davault_probe_"+uuid.NewString())
	if err := os.WriteFile(probe, []byte("ok"), 0o600); err != nil {
		return fmt.Errorf("localfs write probe failed: %w", err)
	}
	return os.Remove(probe)
}

func (d *LocalFSDriver) Close() error { return nil }
