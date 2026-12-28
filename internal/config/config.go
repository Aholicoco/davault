package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration wraps time.Duration for clean YAML marshaling/unmarshaling.
type Duration struct {
	time.Duration
}

func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	var s string
	if err := value.Decode(&s); err != nil {
		return err
	}
	if strings.TrimSpace(s) == "" {
		d.Duration = 0
		return nil
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	d.Duration = parsed
	return nil
}

func (d Duration) MarshalYAML() (any, error) {
	return d.Duration.String(), nil
}

type Config struct {
	Server      ServerConfig      `yaml:"server"`
	Storage     StorageConfig     `yaml:"storage"`
	Security    SecurityConfig    `yaml:"security"`
	Backup      BackupConfig      `yaml:"backup"`
	Maintenance MaintenanceConfig `yaml:"maintenance"`
}

type ServerConfig struct {
	ListenAddr    string `yaml:"listen_addr"`
	WebDAVPrefix  string `yaml:"webdav_prefix"`
	SessionSecret string `yaml:"session_secret"`
}

type StorageConfig struct {
	DataDir  string `yaml:"data_dir"`
	LocalDir string `yaml:"local_dir"`
	TempDir  string `yaml:"temp_dir"`
	DBPath   string `yaml:"db_path"`
}

type SecurityConfig struct {
	MasterPassword string `yaml:"master_password"`
	AdminUsername  string `yaml:"admin_username"`
	AdminPassword  string `yaml:"admin_password"`
}

type BackupConfig struct {
	SmallFileThreshold int64    `yaml:"small_file_threshold"`
	PackTargetSize     int64    `yaml:"pack_target_size"`
	PackFlushInterval  Duration `yaml:"pack_flush_interval"`
	ChunkSize          int64    `yaml:"chunk_size"`
	DebounceDelay      Duration `yaml:"debounce_delay"`
	MinEvictReplicas   int      `yaml:"min_evict_replicas"`
	IgnorePatterns     []string `yaml:"ignore_patterns"`
}

type MaintenanceConfig struct {
	AutoEvictEnabled     bool     `yaml:"auto_evict_enabled"`
	MaxLocalBytes        int64    `yaml:"max_local_bytes"`
	DiskHighWatermarkPct float64  `yaml:"disk_high_watermark_pct"`
	DiskLowWatermarkPct  float64  `yaml:"disk_low_watermark_pct"`
	EvictMinAge          Duration `yaml:"evict_min_age"`
	EvictInterval        Duration `yaml:"evict_interval"`

	GCEnabled          bool     `yaml:"gc_enabled"`
	GCInterval         Duration `yaml:"gc_interval"`
	TrashRetentionDays int      `yaml:"trash_retention_days"`
	KeepLastVersions   int      `yaml:"keep_last_versions"`
	CompactDeadRatio   float64  `yaml:"compact_dead_ratio"`

	VerifyEnabled     bool     `yaml:"verify_enabled"`
	VerifyInterval    Duration `yaml:"verify_interval"`
	VerifyFullDecrypt bool     `yaml:"verify_full_decrypt"`
	VerifyAutoHeal    bool     `yaml:"verify_auto_heal"`
}

func Default() *Config {
	return &Config{
		Server: ServerConfig{
			ListenAddr:   ":8080",
			WebDAVPrefix: "/dav",
		},
		Storage: StorageConfig{
			DataDir: "./data",
		},
		Security: SecurityConfig{
			AdminUsername: "admin",
			AdminPassword: "",
		},
		Backup: BackupConfig{
			SmallFileThreshold: 4 * 1024 * 1024,
			PackTargetSize:     16 * 1024 * 1024,
			PackFlushInterval:  Duration{30 * time.Second},
			ChunkSize:          16 * 1024 * 1024,
			DebounceDelay:      Duration{5 * time.Second},
			MinEvictReplicas:   1,
			IgnorePatterns:     []string{".DS_Store", "._*", "Thumbs.db", "*.tmp"},
		},
		Maintenance: MaintenanceConfig{
			AutoEvictEnabled:     false,
			MaxLocalBytes:        0,
			DiskHighWatermarkPct: 80,
			DiskLowWatermarkPct:  60,
			EvictMinAge:          Duration{24 * time.Hour},
			EvictInterval:        Duration{10 * time.Minute},
			GCEnabled:            true,
			GCInterval:           Duration{6 * time.Hour},
			TrashRetentionDays:   30,
			KeepLastVersions:     5,
			CompactDeadRatio:     0.5,
			VerifyEnabled:        true,
			VerifyInterval:       Duration{24 * time.Hour},
			VerifyFullDecrypt:    false,
			VerifyAutoHeal:       true,
		},
	}
}

// Load reads configuration from an optional YAML file path and applies environment overrides.
func Load(path string) (*Config, error) {
	cfg := Default()
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			if !os.IsNotExist(err) {
				return nil, fmt.Errorf("read config %q: %w", path, err)
			}
		} else if err := yaml.Unmarshal(raw, cfg); err != nil {
			return nil, fmt.Errorf("parse config %q: %w", path, err)
		}
	}

	if v := os.Getenv("DAVAULT_LISTEN"); v != "" {
		cfg.Server.ListenAddr = v
	}
	if v := os.Getenv("DAVAULT_DATA_DIR"); v != "" {
		cfg.Storage.DataDir = v
	}
	if v := os.Getenv("DAVAULT_MASTER_KEY"); v != "" {
		cfg.Security.MasterPassword = v
	}
	if v := os.Getenv("DAVAULT_ADMIN_USER"); v != "" {
		cfg.Security.AdminUsername = v
	}
	if v := os.Getenv("DAVAULT_ADMIN_PASS"); v != "" {
		cfg.Security.AdminPassword = v
	}

	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) Normalize() error {
	if c.Server.ListenAddr == "" {
		c.Server.ListenAddr = ":8080"
	}
	if c.Server.WebDAVPrefix == "" {
		c.Server.WebDAVPrefix = "/dav"
	}
	if !strings.HasPrefix(c.Server.WebDAVPrefix, "/") {
		c.Server.WebDAVPrefix = "/" + c.Server.WebDAVPrefix
	}
	c.Server.WebDAVPrefix = strings.TrimRight(c.Server.WebDAVPrefix, "/")
	if c.Server.WebDAVPrefix == "" {
		c.Server.WebDAVPrefix = "/dav"
	}

	if c.Storage.DataDir == "" {
		c.Storage.DataDir = "./data"
	}
	absData, err := filepath.Abs(c.Storage.DataDir)
	if err != nil {
		return fmt.Errorf("resolve data_dir: %w", err)
	}
	c.Storage.DataDir = absData
	if c.Storage.LocalDir == "" {
		c.Storage.LocalDir = filepath.Join(c.Storage.DataDir, "files")
	}
	if c.Storage.TempDir == "" {
		c.Storage.TempDir = filepath.Join(c.Storage.DataDir, "tmp")
	}
	if c.Storage.DBPath == "" {
		c.Storage.DBPath = filepath.Join(c.Storage.DataDir, "davault.db")
	}

	if c.Security.AdminUsername == "" {
		c.Security.AdminUsername = "admin"
	}
	if c.Backup.SmallFileThreshold <= 0 {
		c.Backup.SmallFileThreshold = 4 * 1024 * 1024
	}
	if c.Backup.PackTargetSize <= 0 {
		c.Backup.PackTargetSize = 16 * 1024 * 1024
	}
	if c.Backup.PackFlushInterval.Duration <= 0 {
		c.Backup.PackFlushInterval.Duration = 30 * time.Second
	}
	if c.Backup.ChunkSize <= 0 {
		c.Backup.ChunkSize = 16 * 1024 * 1024
	}
	if c.Backup.DebounceDelay.Duration < 0 {
		c.Backup.DebounceDelay.Duration = 0
	}
	if c.Backup.MinEvictReplicas < 1 {
		c.Backup.MinEvictReplicas = 1
	}

	if c.Maintenance.DiskHighWatermarkPct <= 0 || c.Maintenance.DiskHighWatermarkPct > 99 {
		c.Maintenance.DiskHighWatermarkPct = 80
	}
	if c.Maintenance.DiskLowWatermarkPct <= 0 || c.Maintenance.DiskLowWatermarkPct >= c.Maintenance.DiskHighWatermarkPct {
		c.Maintenance.DiskLowWatermarkPct = c.Maintenance.DiskHighWatermarkPct * 0.75
	}
	if c.Maintenance.EvictInterval.Duration <= 0 {
		c.Maintenance.EvictInterval.Duration = 10 * time.Minute
	}
	if c.Maintenance.GCInterval.Duration <= 0 {
		c.Maintenance.GCInterval.Duration = 6 * time.Hour
	}
	if c.Maintenance.KeepLastVersions < 1 {
		c.Maintenance.KeepLastVersions = 5
	}
	if c.Maintenance.CompactDeadRatio <= 0 || c.Maintenance.CompactDeadRatio >= 1 {
		c.Maintenance.CompactDeadRatio = 0.5
	}
	if c.Maintenance.VerifyInterval.Duration <= 0 {
		c.Maintenance.VerifyInterval.Duration = 24 * time.Hour
	}
	return nil
}

// ShouldIgnoreBackup returns true if filename or basename matches any ignore pattern.
func (c *BackupConfig) ShouldIgnoreBackup(p string) bool {
	base := filepath.Base(p)
	for _, pat := range c.IgnorePatterns {
		if matched, err := filepath.Match(pat, base); err == nil && matched {
			return true
		}
	}
	return false
}
