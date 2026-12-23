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

	"litepay/internal/config"
	"litepay/internal/service"
	"litepay/internal/store"
	"litepay/internal/web"
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	cfg := config.Load()
	st, err := store.Open(cfg.DBPath, cfg.SecretKey)
	if err != nil {
		slog.Error("failed to initialize database", "path", cfg.DBPath, "err", err)
		os.Exit(1)
	}
	defer func() { _ = st.Close() }()

	adminToken, bootstrapMerchant, err := st.EnsureBootstrapCredentials(cfg.AdminToken)
	if err != nil {
		slog.Error("failed to bootstrap credentials", "err", err)
		os.Exit(1)
	}
	if cfg.AdminToken == "" {
		slog.Info("LitePay admin console ready (token persisted in DB; override via LITEPAY_ADMIN_TOKEN)",
			"admin_url", "http://"+cfg.ListenAddr+"/admin",
			"admin_token", adminToken)
	} else {
		slog.Info("LitePay admin console ready (using LITEPAY_ADMIN_TOKEN)",
			"admin_url", "http://"+cfg.ListenAddr+"/admin")
	}
	if bootstrapMerchant != nil {
		slog.Info("created initial EasyPay-compatible merchant",
			"pid", bootstrapMerchant.PID,
			"merchant_key", bootstrapMerchant.MerchantKey)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	engine := service.NewEngine(cfg, st)
	engine.StartBackgroundWorkers(ctx)

	srv := web.NewServer(engine, adminToken)
	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       20 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		slog.Info("LitePay HTTP gateway listening", "addr", cfg.ListenAddr)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("HTTP server failed", "err", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	slog.Info("shutting down LitePay...")
	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutCtx)
}
