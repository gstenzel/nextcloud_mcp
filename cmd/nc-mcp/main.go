// Command nc-mcp runs the stateless MCP Server ExApp.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gstenzel/nextcloud_mcp/appinfo"
	"github.com/gstenzel/nextcloud_mcp/internal/app"
	"github.com/gstenzel/nextcloud_mcp/internal/observability"
)

const shutdownTimeout = 65 * time.Second

func main() {
	logger, err := observability.NewLogger(os.Stdout, os.Getenv("NCMCP_LOG_LEVEL"))
	if err != nil {
		slog.New(slog.NewJSONHandler(os.Stdout, nil)).Error("invalid logging configuration", "error", err)
		os.Exit(1)
	}
	if err := run(logger); err != nil {
		logger.Error("nc-mcp stopped", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) (err error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := app.LoadConfig(os.Getenv)
	if err != nil {
		return fmt.Errorf("configuration: %w", err)
	}

	if len(os.Args) > 1 {
		if len(os.Args) != 2 || os.Args[1] != "--healthcheck" {
			return errors.New("unsupported command option")
		}
		return probeHeartbeat(cfg)
	}
	transportMode := "tcp"
	if os.Getenv("HP_SHARED_KEY") != "" {
		transportMode = "harp"
	}
	logger.Info("starting nc-mcp", "app_id", cfg.AppAPI.AppID,
		"version", appinfo.Version(), "appapi_version", cfg.AppAPI.AppVersion, "transport", transportMode,
		"listen_addr", cfg.ListenAddr)

	// Not ctx: in-flight requests should finish during graceful shutdown.
	service, err := app.New(context.Background(), cfg, logger)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, service.Close()) }()

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           observability.HTTP(logger, service.Handler()),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       time.Minute,
		IdleTimeout:       2 * time.Minute,
		WriteTimeout:      55 * time.Second,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          observability.ServerErrorLog(logger),
	}

	// Keep the FRP transport alive while HTTP requests drain after SIGTERM.
	transportCtx, stopTransport := context.WithCancel(context.Background())
	defer stopTransport()
	listener, cleanup, transportErr, err := startTransport(transportCtx, cfg, logger)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, cleanup()) }()
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(listener) }()
	logger.Info("listening", "network", listener.Addr().Network(), "addr", listener.Addr().String())

	// Kubernetes/Argo image upgrades do not necessarily trigger /enabled.
	// Keep heartbeat available while Nextcloud may still be starting.
	syncCtx, cancelSync := context.WithCancel(ctx)
	syncDone := make(chan struct{})
	go func() {
		defer close(syncDone)
		service.SyncSettings(syncCtx)
	}()
	defer func() { cancelSync(); <-syncDone }()

	select {
	case err := <-serveErr:
		return fmt.Errorf("serving: %w", err)
	case err := <-transportErr:
		_ = srv.Close()
		return fmt.Errorf("transport: %w", err)
	case <-ctx.Done():
	}
	logger.Info("shutdown requested; draining requests")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Warn("closing open streams after shutdown timeout")
		return srv.Close()
	}
	logger.Info("shutdown complete")

	return nil
}
