package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/polyxmedia/mnemos/internal/config"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func isPostgresStorage(cfg config.Config) bool {
	return strings.EqualFold(strings.TrimSpace(cfg.Storage.Driver), "postgres")
}

func storageOptions(cfg config.Config) (storage.Options, error) {
	driver := strings.ToLower(strings.TrimSpace(cfg.Storage.Driver))
	if driver == "" {
		driver = "sqlite"
	}
	lifetime := storage.DefaultPGConnMaxLifetime
	if raw := strings.TrimSpace(cfg.Storage.ConnMaxLifetime); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil || parsed <= 0 {
			return storage.Options{}, fmt.Errorf("storage.conn_max_lifetime must be a positive duration")
		}
		lifetime = parsed
	}
	timeout := storage.DefaultPGConnectTimeout
	if raw := strings.TrimSpace(cfg.Storage.ConnectTimeout); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil || parsed <= 0 {
			return storage.Options{}, fmt.Errorf("storage.connect_timeout must be a positive duration")
		}
		timeout = parsed
	}
	return storage.Options{
		Driver:          driver,
		Path:            cfg.Storage.Path,
		DSN:             storage.ResolvePostgresDSN(cfg.Storage.DSN),
		MaxOpenConns:    cfg.Storage.MaxOpenConns,
		MaxIdleConns:    cfg.Storage.MaxIdleConns,
		ConnMaxLifetime: lifetime,
		ConnectTimeout:  timeout,
		DisablePGTrgm:   !cfg.Storage.PGTrgm,
	}, nil
}

func openStorageDB(ctx context.Context, cfg config.Config) (*storage.DB, error) {
	opts, err := storageOptions(cfg)
	if err != nil {
		return nil, err
	}
	return storage.OpenConfigured(ctx, opts)
}

func storageLocation(cfg config.Config) string {
	if isPostgresStorage(cfg) {
		return storage.RedactDSN(storage.ResolvePostgresDSN(cfg.Storage.DSN))
	}
	return cfg.Storage.Path
}
