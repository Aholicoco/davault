package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

const MaskedSecret = "••••••••"

// PutResult is returned by a driver after successfully storing an object.
type PutResult struct {
	RemoteRef string
	Size      int64
}

// BackendDriver defines the unified storage SPI implemented by all remote backup backends.
type BackendDriver interface {
	Type() string
	Put(ctx context.Context, key string, r io.Reader, size int64) (*PutResult, error)
	// GetRange reads `length` bytes starting at `offset`. length <= 0 reads to EOF.
	GetRange(ctx context.Context, key string, remoteRef string, offset int64, length int64) (io.ReadCloser, error)
	Delete(ctx context.Context, key string, remoteRef string) error
	Stat(ctx context.Context, key string, remoteRef string) (int64, error)
	TestConnection(ctx context.Context) error
	Close() error
}

// ManifestPinner is implemented by backends (such as Telegram) that pin the latest
// encrypted manifest message so bare-metal recovery works without channel history scanning.
type ManifestPinner interface {
	PutPinnedManifest(ctx context.Context, data []byte) (*PutResult, error)
	GetPinnedManifest(ctx context.Context) ([]byte, error)
}

// ConfigPersistable allows OAuth drivers (e.g., OneDrive) to persist rotated refresh tokens.
type ConfigPersistable interface {
	SetOnConfigUpdate(fn func(newConfigJSON []byte))
}

// Factory creates a BackendDriver instance from decrypted JSON config.
type Factory func(configJSON []byte) (BackendDriver, error)

// Registry maps driver_type strings to driver factories.
type Registry struct {
	factories map[string]Factory
}

func NewDefaultRegistry() *Registry {
	r := &Registry{factories: make(map[string]Factory)}
	r.Register("localfs", NewLocalFSDriver)
	r.Register("s3", NewS3Driver)
	r.Register("webdav", NewWebDAVDriver)
	r.Register("telegram", NewTelegramDriver)
	r.Register("onedrive", NewOneDriveDriver)
	r.Register("gdrive", NewGDriveDriver)
	return r
}

func (r *Registry) Register(driverType string, factory Factory) {
	r.factories[strings.ToLower(driverType)] = factory
}

func (r *Registry) Build(driverType string, configJSON []byte) (BackendDriver, error) {
	dt := strings.ToLower(driverType)
	f, ok := r.factories[dt]
	if !ok {
		return nil, fmt.Errorf("unsupported storage driver %q", driverType)
	}
	return f(configJSON)
}

func (r *Registry) SupportedTypes() []string {
	order := []string{"localfs", "s3", "webdav", "telegram", "onedrive", "gdrive"}
	seen := make(map[string]bool, len(r.factories))
	out := make([]string, 0, len(r.factories))
	for _, k := range order {
		if _, ok := r.factories[k]; ok {
			out = append(out, k)
			seen[k] = true
		}
	}
	for k := range r.factories {
		if !seen[k] {
			out = append(out, k)
		}
	}
	return out
}

var secretFields = map[string]map[string]bool{
	"s3": {
		"secret_access_key": true,
	},
	"webdav": {
		"password": true,
	},
	"telegram": {
		"bot_tokens": true,
		"api_hash":   true,
	},
	"onedrive": {
		"client_secret": true,
		"refresh_token": true,
	},
	"gdrive": {
		"client_secret":        true,
		"refresh_token":        true,
		"service_account_json": true,
	},
}

// MaskConfig returns a JSON-safe map with secret fields redacted.
func MaskConfig(driverType string, configJSON []byte) (map[string]any, error) {
	m := make(map[string]any)
	if len(configJSON) == 0 {
		return m, nil
	}
	if err := json.Unmarshal(configJSON, &m); err != nil {
		return nil, err
	}
	fields := secretFields[strings.ToLower(driverType)]
	for k := range fields {
		if v, ok := m[k]; ok {
			switch tv := v.(type) {
			case string:
				if tv != "" {
					m[k] = MaskedSecret
				}
			case []any:
				if len(tv) > 0 {
					m[k] = []string{MaskedSecret}
				}
			}
		}
	}
	return m, nil
}

// MergeSecrets keeps existing secret values when incoming fields are empty or MaskedSecret.
func MergeSecrets(driverType string, existingJSON, incomingJSON []byte) ([]byte, error) {
	existing := make(map[string]any)
	if len(existingJSON) > 0 {
		if err := json.Unmarshal(existingJSON, &existing); err != nil {
			return nil, err
		}
	}
	incoming := make(map[string]any)
	if err := json.Unmarshal(incomingJSON, &incoming); err != nil {
		return nil, err
	}
	fields := secretFields[strings.ToLower(driverType)]
	for k := range fields {
		val, exists := incoming[k]
		if !exists {
			if oldVal, ok := existing[k]; ok {
				incoming[k] = oldVal
			}
			continue
		}
		switch tv := val.(type) {
		case string:
			if tv == "" || tv == MaskedSecret {
				if oldVal, ok := existing[k]; ok {
					incoming[k] = oldVal
				}
			}
		case []any:
			keepOld := len(tv) == 0
			if !keepOld {
				for _, item := range tv {
					if s, ok := item.(string); ok && strings.TrimSpace(s) == MaskedSecret {
						keepOld = true
						break
					}
				}
			}
			if keepOld {
				if oldVal, ok := existing[k]; ok {
					incoming[k] = oldVal
				}
			}
		}
	}
	return json.Marshal(incoming)
}

func joinPrefixKey(prefix, key string) string {
	p := strings.Trim(strings.ReplaceAll(prefix, "\\", "/"), "/")
	k := strings.TrimLeft(strings.ReplaceAll(key, "\\", "/"), "/")
	if p == "" {
		return k
	}
	return p + "/" + k
}
