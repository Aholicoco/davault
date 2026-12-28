package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/davault/davault/internal/api"
	"github.com/davault/davault/internal/config"
	"github.com/davault/davault/internal/crypto"
	"github.com/davault/davault/internal/engine"
	"github.com/davault/davault/internal/meta"
	"github.com/davault/davault/internal/storage"
	"github.com/davault/davault/web"
)

func main() {
	configPath := flag.String("config", "", "path to YAML config file")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	cfg, err := config.Load(*configPath)
	if err != nil {
		logger.Error("load config failed", "err", err)
		os.Exit(1)
	}

	if cfg.Security.MasterPassword == "" {
		logger.Warn("DAVAULT_MASTER_KEY / security.master_password is empty; using development default — PLEASE SET A STRONG PASSWORD IN PRODUCTION")
		cfg.Security.MasterPassword = "davault-dev-insecure-master-key"
	}

	store, err := meta.Open(cfg.Storage.DBPath)
	if err != nil {
		logger.Error("open metadata db failed", "path", cfg.Storage.DBPath, "err", err)
		os.Exit(1)
	}
	defer store.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cipher, err := initCipher(ctx, store, cfg.Security.MasterPassword)
	if err != nil {
		logger.Error("initialize encryption cipher failed", "err", err)
		os.Exit(1)
	}

	sessionSecret, err := initSessionSecret(ctx, store, cfg.Server.SessionSecret)
	if err != nil {
		logger.Error("initialize session secret failed", "err", err)
		os.Exit(1)
	}

	adminPass := cfg.Security.AdminPassword
	if adminPass == "" {
		adminPass = "admin123"
	}
	if err := store.EnsureAdminUser(ctx, cfg.Security.AdminUsername, adminPass); err != nil {
		logger.Error("seed admin user failed", "err", err)
		os.Exit(1)
	}

	eng := engine.New(cfg, store, cipher, storage.NewDefaultRegistry(), logger)
	if err := eng.Start(ctx); err != nil {
		logger.Error("start engine failed", "err", err)
		os.Exit(1)
	}
	defer eng.Stop()

	uiFS, err := web.StaticFS()
	if err != nil {
		logger.Error("load embedded web assets failed", "err", err)
		os.Exit(1)
	}

	srvHandler := api.NewServer(cfg, store, cipher, eng, sessionSecret, uiFS, logger)
	httpSrv := &http.Server{
		Addr:              cfg.Server.ListenAddr,
		Handler:           srvHandler,
		ReadHeaderTimeout: 15 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("DaVault started",
			"listen", cfg.Server.ListenAddr,
			"webdav", cfg.Server.WebDAVPrefix+"/",
			"data_dir", cfg.Storage.DataDir,
		)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		logger.Info("shutting down gracefully", "signal", sig.String())
	case err := <-errCh:
		logger.Error("http server error", "err", err)
		os.Exit(1)
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	_ = httpSrv.Shutdown(shutdownCtx)
	cancel()
}

func initCipher(ctx context.Context, store *meta.Store, masterPassword string) (*crypto.Cipher, error) {
	saltB64, hasSalt, err := store.GetMeta(ctx, "kdf_salt")
	if err != nil {
		return nil, err
	}
	if !hasSalt {
		c, err := crypto.NewCipher(masterPassword, nil)
		if err != nil {
			return nil, err
		}
		sentinel, err := c.KeyCheckSentinel()
		if err != nil {
			return nil, err
		}
		if err := store.SetMeta(ctx, "kdf_salt", base64.StdEncoding.EncodeToString(c.Salt())); err != nil {
			return nil, err
		}
		if err := store.SetMeta(ctx, "key_check", sentinel); err != nil {
			return nil, err
		}
		return c, nil
	}

	salt, err := base64.StdEncoding.DecodeString(saltB64)
	if err != nil {
		return nil, fmt.Errorf("decode kdf_salt: %w", err)
	}
	c, err := crypto.NewCipher(masterPassword, salt)
	if err != nil {
		return nil, err
	}
	sentinel, hasCheck, err := store.GetMeta(ctx, "key_check")
	if err != nil {
		return nil, err
	}
	if hasCheck {
		if err := c.VerifyKeyCheck(sentinel); err != nil {
			return nil, err
		}
	}
	return c, nil
}

func initSessionSecret(ctx context.Context, store *meta.Store, configured string) ([]byte, error) {
	if configured != "" {
		return []byte(configured), nil
	}
	stored, ok, err := store.GetMeta(ctx, "session_secret")
	if err != nil {
		return nil, err
	}
	if ok {
		if decoded, err := base64.StdEncoding.DecodeString(stored); err == nil && len(decoded) >= 16 {
			return decoded, nil
		}
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return nil, err
	}
	if err := store.SetMeta(ctx, "session_secret", base64.StdEncoding.EncodeToString(buf)); err != nil {
		return nil, err
	}
	return buf, nil
}
