// Command paperclip-picoclaw-bridge exposes a Paperclip HTTP-adapter endpoint
// that forwards wakeups to a PicoClaw A2A channel and returns the agent reply.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/afjcjsbx/paperclip-picoclaw-bridge/internal/a2a"
	"github.com/afjcjsbx/paperclip-picoclaw-bridge/internal/bridge"
	"github.com/afjcjsbx/paperclip-picoclaw-bridge/internal/config"
)

// version is overridden at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	if err := run(); err != nil {
		slog.Error("bridge exited with error", "error", err.Error())
		os.Exit(1)
	}
}

func run() error {
	level := slog.LevelInfo
	switch strings.ToLower(strings.TrimSpace(os.Getenv("BRIDGE_LOG_LEVEL"))) {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(logger)

	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}

	client := a2a.NewClient(cfg.PicoclawA2AURL, cfg.PicoclawA2AToken, &http.Client{})
	srv := bridge.NewServer(cfg, client, logger)

	httpServer := &http.Server{
		Addr:              cfg.Addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// ReadTimeout only bounds reading the request; WriteTimeout stays 0 so a
		// long-running PicoClaw task is never cut off by the HTTP server.
		ReadTimeout: 30 * time.Second,
		IdleTimeout: 120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("paperclip-picoclaw-bridge listening",
			"version", version,
			"addr", cfg.Addr,
			"picoclawA2A", cfg.PicoclawA2AURL,
			"paperclipAPI", cfg.PaperclipAPIURL,
			"sessionStrategy", string(cfg.SessionStrategy),
			"sessionKey", cfg.SessionKey,
			"maxWait", cfg.MaxWait.String(),
			"authTokenConfigured", cfg.AuthToken != "",
			"mcpTokenConfigured", cfg.MCPToken != "",
			"mcpEndpoint", "/mcp/paperclip",
			"paperclipAPIKeyConfigured", cfg.PaperclipAPIKey != "",
			"picoclawA2ATokenConfigured", cfg.PicoclawA2AToken != "",
		)
		errCh <- httpServer.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		logger.Info("shutting down bridge")
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			return err
		}
		return nil
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}
