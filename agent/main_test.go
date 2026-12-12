package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testToken is a generated-looking 32-hex secret; tests use the same shape the
// agent's validation expects.
const testToken = "0123456789abcdef0123456789abcdef"

func TestLoadConfigAuthTokenValidation(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		t.Setenv("AUTH_TOKEN", "")
		if _, err := loadConfig(); err == nil {
			t.Fatal("expected an error when AUTH_TOKEN is empty")
		}
	})

	t.Run("too short", func(t *testing.T) {
		t.Setenv("AUTH_TOKEN", "abc123")
		_, err := loadConfig()
		if err == nil {
			t.Fatal("expected an error for a short AUTH_TOKEN")
		}
		if !strings.Contains(err.Error(), "openssl rand -hex 32") {
			t.Errorf("error should suggest generating a token, got: %v", err)
		}
	})

	t.Run("too long", func(t *testing.T) {
		t.Setenv("AUTH_TOKEN", strings.Repeat("a", maxTokenLength+1))
		_, err := loadConfig()
		if err == nil {
			t.Fatal("expected an error for an overlong AUTH_TOKEN")
		}
		if !strings.Contains(err.Error(), "at most 512") {
			t.Errorf("error should state the maximum length, got: %v", err)
		}
	})

	t.Run("maximum length accepted", func(t *testing.T) {
		t.Setenv("AUTH_TOKEN", strings.Repeat("a", maxTokenLength))
		t.Setenv("PORT", "")
		if _, err := loadConfig(); err != nil {
			t.Fatalf("loadConfig rejected a %d-character token: %v", maxTokenLength, err)
		}
	})

	t.Run("placeholder", func(t *testing.T) {
		for _, token := range []string{"change-me", "changeme", "token", "secret", "password", "Change-Me", "PASSWORD"} {
			t.Setenv("AUTH_TOKEN", token)
			_, err := loadConfig()
			if err == nil {
				t.Errorf("expected an error for placeholder AUTH_TOKEN %q", token)
				continue
			}
			if !strings.Contains(err.Error(), "placeholder") {
				t.Errorf("error for %q should mention placeholder, got: %v", token, err)
			}
			if !strings.Contains(err.Error(), "openssl rand -hex 32") {
				t.Errorf("error for %q should suggest generating a token, got: %v", token, err)
			}
		}
	})

	t.Run("whitespace or control characters", func(t *testing.T) {
		for _, token := range []string{
			"0123456789abcde f",     // 16 bytes with one space
			strings.Repeat(" ", 16), // only spaces
			"0123456789abcdef\x01",  // control character
			"0123456789abcdef\t",    // tab
		} {
			t.Setenv("AUTH_TOKEN", token)
			_, err := loadConfig()
			if err == nil {
				t.Errorf("expected an error for AUTH_TOKEN %q", token)
				continue
			}
			if !strings.Contains(err.Error(), "printable ASCII") {
				t.Errorf("error for %q should mention printable ASCII, got: %v", token, err)
			}
		}
	})

	t.Run("valid", func(t *testing.T) {
		t.Setenv("AUTH_TOKEN", testToken)
		t.Setenv("PORT", "")
		t.Setenv("CERT_DIR", "")
		t.Setenv("DISK_PATH", "")

		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig returned an error: %v", err)
		}
		if cfg.AuthToken != testToken {
			t.Errorf("AuthToken = %q, want %q", cfg.AuthToken, testToken)
		}
		if cfg.Port != "8443" {
			t.Errorf("Port = %q, want %q", cfg.Port, "8443")
		}
		if cfg.CertDir != "/certs" {
			t.Errorf("CertDir = %q, want %q", cfg.CertDir, "/certs")
		}
		if cfg.DiskPath != "/" {
			t.Errorf("DiskPath = %q, want %q", cfg.DiskPath, "/")
		}
	})
}

func TestAuthMiddleware(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	tests := []struct {
		name           string
		requestHeader  string
		expectedStatus int
	}{
		{"missing header", "", http.StatusUnauthorized},
		{"wrong scheme", "Basic " + testToken, http.StatusUnauthorized},
		{"wrong token same length", "Bearer " + strings.Repeat("f", len(testToken)), http.StatusUnauthorized},
		{"truncated token", "Bearer " + testToken[:len(testToken)-1], http.StatusUnauthorized},
		{"overlong token", "Bearer " + testToken + "x", http.StatusUnauthorized},
		{"empty token", "Bearer ", http.StatusUnauthorized},
		{"correct token", "Bearer " + testToken, http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			middleware := authMiddleware(testToken, handler)
			req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
			if tt.requestHeader != "" {
				req.Header.Set("Authorization", tt.requestHeader)
			}
			rr := httptest.NewRecorder()
			middleware.ServeHTTP(rr, req)
			if rr.Code != tt.expectedStatus {
				t.Errorf("expected status %v, got %v", tt.expectedStatus, rr.Code)
			}
		})
	}
}

func TestCheckHealth(t *testing.T) {
	t.Run("healthy", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/healthz" {
				t.Errorf("path = %q, want /healthz", r.URL.Path)
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		if err := checkHealth(srv.URL + "/healthz"); err != nil {
			t.Fatalf("checkHealth returned an error: %v", err)
		}
	})

	t.Run("unhealthy", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer srv.Close()

		if err := checkHealth(srv.URL + "/healthz"); err == nil {
			t.Fatal("expected an error for a 500 response")
		}
	})

	t.Run("unreachable", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		url := srv.URL + "/healthz"
		srv.Close()

		if err := checkHealth(url); err == nil {
			t.Fatal("expected an error for a closed server")
		}
	})
}

func TestRoutes(t *testing.T) {
	a := &agent{cfg: config{AuthToken: testToken, DiskPath: "/"}}
	mux := newMux(a)

	tests := []struct {
		name           string
		method         string
		path           string
		auth           string
		expectedStatus int
	}{
		{"healthz without auth", http.MethodGet, "/healthz", "", http.StatusOK},
		{"healthz wrong method", http.MethodPost, "/healthz", "", http.StatusMethodNotAllowed},
		{"metrics without auth", http.MethodGet, "/metrics", "", http.StatusUnauthorized},
		{"metrics wrong token", http.MethodGet, "/metrics", "Bearer wrong", http.StatusUnauthorized},
		{"metrics wrong method", http.MethodPost, "/metrics", "Bearer " + testToken, http.StatusMethodNotAllowed},
		{"unknown path", http.MethodGet, "/", "", http.StatusNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.path, nil)
			if tt.auth != "" {
				req.Header.Set("Authorization", tt.auth)
			}
			rr := httptest.NewRecorder()
			mux.ServeHTTP(rr, req)
			if rr.Code != tt.expectedStatus {
				t.Errorf("expected status %v, got %v", tt.expectedStatus, rr.Code)
			}
		})
	}
}

func TestHealthzBody(t *testing.T) {
	mux := newMux(&agent{cfg: config{AuthToken: testToken}})
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	if got := strings.TrimSpace(rr.Body.String()); got != "ok" {
		t.Errorf("body = %q, want %q", got, "ok")
	}
}

func TestHostHostnameFromHostEtc(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hostname"), []byte("homelab-host\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOST_ETC", dir)

	name, err := hostHostname()
	if err != nil {
		t.Fatalf("hostHostname returned an error: %v", err)
	}
	if name != "homelab-host" {
		t.Errorf("hostname = %q, want %q", name, "homelab-host")
	}
}

func TestHostHostnameFallsBackToOS(t *testing.T) {
	t.Setenv("HOST_ETC", t.TempDir()) // no hostname file inside

	name, err := hostHostname()
	if err != nil {
		t.Fatalf("hostHostname returned an error: %v", err)
	}
	want, err := os.Hostname()
	if err != nil {
		t.Skipf("os.Hostname failed: %v", err)
	}
	if name != want {
		t.Errorf("hostname = %q, want %q", name, want)
	}
}
