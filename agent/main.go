package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/moby/moby/client"
	"github.com/shirou/gopsutil/v4/cpu"
)

const (
	minTokenLength = 16
	// maxTokenLength mirrors the server's add-host limit; a longer token would
	// be accepted here but rejected when the host is registered.
	maxTokenLength = 512
)

// placeholderTokens are values people copy from examples and forget to change.
var placeholderTokens = map[string]struct{}{
	"change-me": {},
	"changeme":  {},
	"token":     {},
	"secret":    {},
	"password":  {},
}

type config struct {
	AuthToken string
	Port      string
	CertDir   string
	DiskPath  string
}

func loadConfig() (config, error) {
	cfg := config{
		AuthToken: os.Getenv("AUTH_TOKEN"),
		Port:      envOrDefault("PORT", "8443"),
		CertDir:   envOrDefault("CERT_DIR", "/certs"),
		DiskPath:  envOrDefault("DISK_PATH", "/"),
	}
	if err := validateToken(cfg.AuthToken); err != nil {
		return config{}, err
	}
	return cfg, nil
}

func validateToken(token string) error {
	if token == "" {
		return errors.New("AUTH_TOKEN is required; generate one with: openssl rand -hex 32")
	}
	if _, placeholder := placeholderTokens[strings.ToLower(token)]; placeholder {
		return errors.New("AUTH_TOKEN is a well-known placeholder; generate a real secret with: openssl rand -hex 32")
	}
	if len(token) > maxTokenLength {
		return fmt.Errorf("AUTH_TOKEN must be at most %d characters (the server rejects longer tokens)", maxTokenLength)
	}
	if len(token) < minTokenLength {
		return fmt.Errorf("AUTH_TOKEN must be at least %d characters; generate one with: openssl rand -hex 32", minTokenLength)
	}
	// Match the server's add-host form: the token is sent as a bearer header,
	// so it must be printable ASCII with no whitespace or control characters.
	for i := 0; i < len(token); i++ {
		if token[i] < 0x21 || token[i] > 0x7e {
			return errors.New("AUTH_TOKEN must contain only printable ASCII characters and no spaces")
		}
	}
	return nil
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

type SystemInfo struct {
	Hostname  string  `json:"hostname"`
	OS        string  `json:"os"`
	Platform  string  `json:"platform"`
	Arch      string  `json:"arch"`
	Uptime    uint64  `json:"uptime_seconds"`
	CPUUsage  float64 `json:"cpu_usage_percent"`
	CPUCores  int     `json:"cpu_cores"`
	MemTotal  uint64  `json:"mem_total"`
	MemUsed   uint64  `json:"mem_used"`
	MemFree   uint64  `json:"mem_free"`
	MemPct    float64 `json:"mem_percent"`
	DiskTotal uint64  `json:"disk_total"`
	DiskUsed  uint64  `json:"disk_used"`
}

type ContainerInfo struct {
	ID          string   `json:"id"`
	Names       []string `json:"names"`
	Image       string   `json:"image"`
	State       string   `json:"state"`
	Status      string   `json:"status"`
	Ports       []string `json:"ports"`
	MemoryUsage uint64   `json:"memory_usage"` // bytes
	CPUUsage    float64  `json:"cpu_usage"`    // percent
}

type MetricsResponse struct {
	System     SystemInfo      `json:"system"`
	Containers []ContainerInfo `json:"containers"`
}

type agent struct {
	cfg      config
	hostname string
	docker   *client.Client

	dockerState stateTracker
	diskState   stateTracker
}

// newAgent returns an agent ready to serve. The zero value of the state
// trackers is healthy, so a failure is logged once when it starts.
func newAgent(cfg config, hostname string, docker *client.Client) *agent {
	return &agent{cfg: cfg, hostname: hostname, docker: docker}
}

// stateTracker remembers the last observed health of a subsystem so callers
// log transitions instead of repeating the same line on every request.
type stateTracker struct {
	mu        sync.Mutex
	unhealthy bool
}

// set records ok and reports whether it differs from the previous state. The
// zero value counts as healthy.
func (s *stateTracker) set(ok bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	unhealthy := !ok
	if s.unhealthy == unhealthy {
		return false
	}
	s.unhealthy = unhealthy
	return true
}

// tokensMatch compares SHA-256 digests so the comparison time does not depend
// on the supplied token's length.
func tokensMatch(got, want string) bool {
	gotHash := sha256.Sum256([]byte(got))
	wantHash := sha256.Sum256([]byte(want))
	return subtle.ConstantTimeCompare(gotHash[:], wantHash[:]) == 1
}

func authMiddleware(expectedToken string, next http.HandlerFunc) http.HandlerFunc {
	const prefix = "Bearer "
	return func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if len(auth) <= len(prefix) || !strings.EqualFold(auth[:len(prefix)], prefix) {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		if !tokensMatch(auth[len(prefix):], expectedToken) {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	}
}

func newMux(a *agent) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", authMiddleware(a.cfg.AuthToken, http.HandlerFunc(a.handleMetrics)))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintln(w, "ok")
	})
	return mux
}

func (a *agent) handleMetrics(w http.ResponseWriter, r *http.Request) {
	containersCh := make(chan []ContainerInfo, 1)
	go func() {
		containersCh <- a.collectContainers(r.Context())
	}()

	// cpu.Percent(0, false) would report usage since the previous call, which is
	// meaningless on the first request. Sample for a short interval instead.
	cpuCh := make(chan float64, 1)
	go func() {
		var pct float64
		percents, err := cpu.PercentWithContext(r.Context(), 500*time.Millisecond, false)
		if err == nil && len(percents) > 0 {
			pct = percents[0]
		}
		cpuCh <- pct
	}()

	containers := <-containersCh
	resp := MetricsResponse{
		System:     a.collectSystem(<-cpuCh),
		Containers: containers,
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		log.Printf("Failed to write metrics response: %v", err)
	}
}

func hostHostname() (string, error) {
	if etc := os.Getenv("HOST_ETC"); etc != "" {
		if data, err := os.ReadFile(filepath.Join(etc, "hostname")); err == nil {
			if name := strings.TrimSpace(string(data)); name != "" {
				return name, nil
			}
		}
	}
	return os.Hostname()
}

const healthcheckTimeout = 3 * time.Second

// checkHealth pings the local agent over TLS. Certificate verification is
// deliberately skipped: the agent serves a self-signed, pinned certificate and
// this is a loopback self-check from inside the container (127.0.0.1 only), so
// there is no hostname or CA to validate against.
func checkHealth(url string) error {
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // #nosec G402 -- loopback self-check only
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{Timeout: healthcheckTimeout, Transport: transport}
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
	return fmt.Sprintf("https://127.0.0.1:%s/healthz", envOrDefault("PORT", "8443"))
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		if err := checkHealth(healthcheckURL()); err != nil {
			log.Printf("Healthcheck failed: %v", err)
			os.Exit(1)
		}
		return
	}

	cfg, err := loadConfig()
	if err != nil {
		log.Fatalf("Configuration error: %v", err)
	}

	hostname, err := hostHostname()
	if err != nil {
		log.Printf("Could not determine hostname: %v", err)
	}

	cert, err := ensureCertificate(cfg.CertDir, hostname)
	if err != nil {
		log.Fatalf("Certificate setup failed: %v", err)
	}
	log.Printf("TLS certificate SHA-256 fingerprint: %s", certificateFingerprint(cert.Leaf))

	docker, err := client.New(client.FromEnv)
	if err != nil {
		log.Printf("Docker client unavailable, serving system metrics only: %v", err)
	}
	if docker != nil {
		defer func() {
			if err := docker.Close(); err != nil {
				log.Printf("Failed to close Docker client: %v", err)
			}
		}()
	}

	a := newAgent(cfg, hostname, docker)

	server := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           newMux(a),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert},
		},
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Bind before logging so "Agent listening" is only printed once the socket
	// is actually accepting connections. A bind failure exits non-zero.
	ln, err := net.Listen("tcp", ":"+cfg.Port)
	if err != nil {
		log.Fatalf("Failed to listen on :%s: %v", cfg.Port, err)
	}
	tlsListener := tls.NewListener(ln, server.TLSConfig)
	log.Printf("Agent listening on %s (TLS)", ln.Addr().String())

	errCh := make(chan error, 1)
	go func() {
		errCh <- server.Serve(tlsListener)
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("Server failed: %v", err)
		}
	case <-ctx.Done():
		log.Println("Shutting down...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			log.Printf("Shutdown error: %v", err)
		}
	}
}
