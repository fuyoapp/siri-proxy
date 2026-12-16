package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"siri-proxy/internal/config"
	"siri-proxy/internal/server"
	"siri-proxy/internal/upstream"
)

func main() {
	envFile := flag.String("env", ".env", "optional path to .env file")
	flag.Parse()

	cfg, err := config.Load(*envFile)
	if err != nil {
		slog.Error("configuration error", "err", err)
		os.Exit(1)
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: cfg.LogLevel,
	}))
	slog.SetDefault(logger)

	upstreamClient := upstream.NewClient(cfg, nil)
	srv := server.New(cfg, upstreamClient, logger)

	httpServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Routes(),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	logger.Info("starting siri-proxy",
		"addr", cfg.ListenAddr,
		"base_url", cfg.BaseURL,
		"model", cfg.ModelName,
		"compose_model", cfg.ComposeModelName,
		"vision_model", cfg.VisionModelName,
		"vision_enabled", cfg.VisionEnabled,
		"auth_enabled", cfg.AuthToken != "",
		"timezone", cfg.TimezoneName,
	)

	errCh := make(chan error, 1)
	go func() {
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		logger.Info("shutting down", "signal", sig.String())
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(ctx); err != nil {
			logger.Error("graceful shutdown failed", "err", err)
		}
	case err := <-errCh:
		if err != nil {
			logger.Error("http server error", "err", err)
			os.Exit(1)
		}
	}
}
