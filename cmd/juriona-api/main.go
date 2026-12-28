package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"juriona/internal/config"
	"juriona/internal/db"
	"juriona/internal/httpapi"
	"juriona/internal/security"
)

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
	bootstrapCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	created, err := db.EnsureInitialLawyer(bootstrapCtx, pool, cfg.InitialLawyerEmail, cfg.InitialLawyerPasswordFile)
	cancel()
	if err != nil {
		logger.Error("initialize first lawyer", "error", err)
		os.Exit(1)
	}
	if created {
		logger.Info("created initial lawyer with management permission", "email", cfg.InitialLawyerEmail, "password_file", cfg.InitialLawyerPasswordFile)
	}

	api := &httpapi.API{DB: pool, Config: cfg, Logger: logger, Secrets: secretManager}
	defer api.Close()
	server := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           api.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       2 * time.Minute,
		WriteTimeout:      15 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    1 << 20,
	}

	serverErrors := make(chan error, 1)
	go func() {
		logger.Info("juriona API listening", "addr", cfg.HTTPAddr, "environment", cfg.Environment)
		serverErrors <- server.ListenAndServe()
	}()

	stopCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	select {
	case err := <-serverErrors:
		if !errors.Is(err, http.ErrServerClosed) {
			logger.Error("HTTP server stopped", "error", err)
			os.Exit(1)
		}
	case <-stopCtx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			logger.Error("shutdown HTTP server", "error", err)
		}
	}
}
