package engine

import (
	"context"
	"fmt"
	"sync"

	"github.com/davault/davault/internal/crypto"
	"github.com/davault/davault/internal/meta"
	"github.com/davault/davault/internal/storage"
)

// BackendManager caches live storage.BackendDriver instances keyed by backend ID.
type BackendManager struct {
	store    *meta.Store
	cipher   *crypto.Cipher
	registry *storage.Registry

	mu      sync.Mutex
	drivers map[string]cachedDriver
}

type cachedDriver struct {
	encryptedConfig string
	driver          storage.BackendDriver
}

func NewBackendManager(store *meta.Store, cipher *crypto.Cipher, registry *storage.Registry) *BackendManager {
	if registry == nil {
		registry = storage.NewDefaultRegistry()
	}
	return &BackendManager{
		store:    store,
		cipher:   cipher,
		registry: registry,
		drivers:  make(map[string]cachedDriver),
	}
}

func (m *BackendManager) Registry() *storage.Registry {
	return m.registry
}

// BuildTransientDriver instantiates a driver directly from raw JSON config without saving to SQLite.
func (m *BackendManager) BuildTransientDriver(driverType string, rawConfig []byte) (storage.BackendDriver, error) {
	return m.registry.Build(driverType, rawConfig)
}

func (m *BackendManager) GetDriver(ctx context.Context, backendID string) (*meta.RemoteBackend, storage.BackendDriver, error) {
	b, err := m.store.GetBackendByID(ctx, backendID)
	if err != nil {
		return nil, nil, err
	}
	drv, err := m.getOrBuild(b.ID, b.DriverType, b.EncryptedConfig)
	if err != nil {
		return b, nil, err
	}
	return b, drv, nil
}

func (m *BackendManager) GetDriverFromCandidate(c meta.SyncedCandidate) (storage.BackendDriver, error) {
	return m.getOrBuild(c.BackendID, c.DriverType, c.EncryptedConfig)
}

func (m *BackendManager) getOrBuild(id, driverType, encryptedConfig string) (storage.BackendDriver, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cd, ok := m.drivers[id]; ok && cd.encryptedConfig == encryptedConfig {
		return cd.driver, nil
	} else if ok {
		_ = cd.driver.Close()
		delete(m.drivers, id)
	}
	plainCfg, err := m.cipher.DecryptSecret(encryptedConfig)
	if err != nil {
		return nil, fmt.Errorf("decrypt config for backend %s: %w", id, err)
	}
	drv, err := m.registry.Build(driverType, plainCfg)
	if err != nil {
		return nil, fmt.Errorf("build driver %s (%s): %w", driverType, id, err)
	}
	if persistable, ok := drv.(storage.ConfigPersistable); ok {
		backendID := id
		persistable.SetOnConfigUpdate(func(updatedJSON []byte) {
			enc, err := m.cipher.EncryptSecret(updatedJSON)
			if err != nil {
				return
			}
			b, err := m.store.GetBackendByID(context.Background(), backendID)
			if err != nil {
				return
			}
			b.EncryptedConfig = enc
			if err := m.store.UpdateBackend(context.Background(), b); err != nil {
				return
			}
			m.mu.Lock()
			if cur, exists := m.drivers[backendID]; exists {
				cur.encryptedConfig = enc
				m.drivers[backendID] = cur
			}
			m.mu.Unlock()
		})
	}
	m.drivers[id] = cachedDriver{
		encryptedConfig: encryptedConfig,
		driver:          drv,
	}
	return drv, nil
}

func (m *BackendManager) Invalidate(backendID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cd, ok := m.drivers[backendID]; ok {
		_ = cd.driver.Close()
		delete(m.drivers, backendID)
	}
}

func (m *BackendManager) InvalidateAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, cd := range m.drivers {
		_ = cd.driver.Close()
		delete(m.drivers, id)
	}
}

func (m *BackendManager) TestBackend(ctx context.Context, backendID string) error {
	_, drv, err := m.GetDriver(ctx, backendID)
	if err != nil {
		_ = m.store.UpdateBackendStatus(ctx, backendID, meta.BackendStatusError, err.Error())
		return err
	}
	if err := drv.TestConnection(ctx); err != nil {
		_ = m.store.UpdateBackendStatus(ctx, backendID, meta.BackendStatusError, err.Error())
		return err
	}
	_ = m.store.UpdateBackendStatus(ctx, backendID, meta.BackendStatusHealthy, "")
	return nil
}

func (m *BackendManager) Close() {
	m.InvalidateAll()
}
