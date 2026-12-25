package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"juriona/internal/config"
	"juriona/internal/db"
	"juriona/internal/httpapi"
	"juriona/internal/security"
)

// The worker has the same image and configuration as the API, but does not
// bind an HTTP port. PostgreSQL-backed job claiming keeps multiple worker
// instances safe through FOR UPDATE SKIP LOCKED.
func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg, err := config.Load()
	if err != nil {
		logger.Error("load configuration", "error", err)
		os.Exit(1)
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		logger.Error("open database", "error", err)
		os.Exit(1)
	}
	defer pool.Close()
	if err := os.MkdirAll(cfg.FileStorageDir, 0o750); err != nil {
		logger.Error("create file storage directory", "error", err)
		os.Exit(1)
	}
	if err := os.MkdirAll(cfg.BackupDir, 0o750); err != nil {
		logger.Error("create backup directory", "error", err)
		os.Exit(1)
	}
	secretManager, err := security.NewSecretManager(security.ManagerConfig{
		Mode:           cfg.SecretManagerMode,
		EncryptionKey:  cfg.EncryptionKey,
		VaultAddress:   cfg.VaultAddress,
		VaultToken:     cfg.VaultToken,
		VaultKey:       cfg.VaultTransitKey,
		VaultNamespace: cfg.VaultNamespace,
	})
	if err != nil {
		logger.Error("configure secret manager", "error", err)
		os.Exit(1)
	}

	api := &httpapi.API{DB: pool, Config: cfg, Logger: logger, Secrets: secretManager}
	defer api.Close()
	workerCtx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	api.StartWorkers(workerCtx)
	logger.Info("juriona worker started", "environment", cfg.Environment)
	<-workerCtx.Done()
	logger.Info("juriona worker stopped")
}
