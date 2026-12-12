package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

//go:embed public
var publicFiles embed.FS

func envOrDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

type serverConfig struct {
	Port          string
	DBPath        string
	AuthEnabled   bool
	AdminUser     string
	AdminPassword string
	AllowedHosts  []string
}

// configFromEnv reads and validates the server configuration. Invalid values
// are hard errors so a misconfigured container fails loudly at startup instead
// of running with unexpected security settings.
func configFromEnv() (serverConfig, error) {
	cfg := serverConfig{
		Port:          envOrDefault("PORT", "8080"),
		DBPath:        envOrDefault("DB_PATH", "data.db"),
		AdminUser:     envOrDefault("ADMIN_USER", "admin"),
		AdminPassword: os.Getenv("ADMIN_PASSWORD"),
		AllowedHosts:  parseAllowedHosts(os.Getenv("ALLOWED_HOSTS")),
	}

	if raw := os.Getenv("AUTH_ENABLED"); raw != "" {
		enabled, err := strconv.ParseBool(raw)
		if err != nil {
			return serverConfig{}, fmt.Errorf("AUTH_ENABLED must be a boolean (true/false): %q", raw)
		}
		cfg.AuthEnabled = enabled
	}

	if cfg.AuthEnabled && cfg.AdminPassword == "" {
		return serverConfig{}, errors.New("AUTH_ENABLED=true requires ADMIN_PASSWORD to be set")
	}

	return cfg, nil
}

func parseAllowedHosts(raw string) []string {
	var hosts []string
	for _, part := range strings.Split(raw, ",") {
		host := normalizeHost(part)
		if host != "" {
			hosts = append(hosts, host)
		}
	}
	return hosts
}

const healthcheckTimeout = 3 * time.Second

// checkHealth probes url and returns an error unless it answers 200 OK. It is
// used by the "healthcheck" subcommand inside the scratch runtime image.
func checkHealth(url string) error {
	client := &http.Client{Timeout: healthcheckTimeout}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status: %s", resp.Status)
	}
	return nil
}

func healthcheckURL() string {
	return "http://127.0.0.1:" + envOrDefault("PORT", "8080") + "/healthz"
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		if err := checkHealth(healthcheckURL()); err != nil {
			slog.Error("healthcheck failed", "error", err)
			os.Exit(1)
		}
		return
	}

	if err := run(); err != nil {
		slog.Error("server failed", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := configFromEnv()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := initDB(cfg.DBPath)
	if err != nil {
		return fmt.Errorf("%w (is the data directory writable by uid 65532?)", err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			slog.Error("closing database failed", "error", err)
		}
	}()

	app := &App{
		DB:            db,
		AuthEnabled:   cfg.AuthEnabled,
		AdminUser:     cfg.AdminUser,
		AdminPassword: cfg.AdminPassword,
		AllowedHosts:  cfg.AllowedHosts,
		Ctx:           ctx,
	}
	if !cfg.AuthEnabled {
		slog.Info("authentication is disabled (set AUTH_ENABLED=true to require HTTP Basic auth)")
	} else {
		slog.Info("HTTP Basic authentication enabled", "user", cfg.AdminUser)
	}
	if len(cfg.AllowedHosts) == 0 {
		slog.Info("ALLOWED_HOSTS is not set; set it to a comma-separated hostname list to mitigate DNS rebinding")
	} else {
		slog.Info("Host header allowlist enabled", "hosts", cfg.AllowedHosts)
	}

	pollerDone := make(chan struct{})
	go func() {
		defer close(pollerDone)
		app.startPoller(ctx)
	}()

	server := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           app.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ln, err := net.Listen("tcp", ":"+cfg.Port)
	if err != nil {
		return fmt.Errorf("listen on port %s: %w", cfg.Port, err)
	}
	slog.Info("server listening", "addr", ln.Addr().String())

	errCh := make(chan error, 1)
	go func() {
		errCh <- server.Serve(ln)
	}()

	var serveErr error
	select {
	case <-ctx.Done():
		slog.Info("shutdown signal received")
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr = err
		}
		stop()
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("graceful shutdown failed", "error", err)
	}

	<-pollerDone
	app.pollWG.Wait()

	if serveErr != nil {
		return fmt.Errorf("HTTP server failed: %w", serveErr)
	}
	return nil
}
