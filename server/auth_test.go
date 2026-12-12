package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestConfigAuthDefaultsToDisabled(t *testing.T) {
	t.Setenv("AUTH_ENABLED", "")
	t.Setenv("ADMIN_PASSWORD", "")
	t.Setenv("ADMIN_USER", "")
	t.Setenv("ALLOWED_HOSTS", "")

	cfg, err := configFromEnv()
	if err != nil {
		t.Fatalf("configFromEnv: %v", err)
	}
	if cfg.AuthEnabled {
		t.Error("auth should be disabled by default")
	}
	if cfg.AdminUser != "admin" {
		t.Errorf("default admin user = %q, want admin", cfg.AdminUser)
	}
}

func TestConfigPasswordAloneDoesNotEnableAuth(t *testing.T) {
	t.Setenv("AUTH_ENABLED", "")
	t.Setenv("ADMIN_PASSWORD", "secret")

	cfg, err := configFromEnv()
	if err != nil {
		t.Fatalf("configFromEnv: %v", err)
	}
	if cfg.AuthEnabled {
		t.Error("ADMIN_PASSWORD alone must not enable auth")
	}
}

func TestConfigAuthEnabledRequiresPassword(t *testing.T) {
	t.Setenv("AUTH_ENABLED", "true")
	t.Setenv("ADMIN_PASSWORD", "")

	if _, err := configFromEnv(); err == nil {
		t.Fatal("AUTH_ENABLED=true without ADMIN_PASSWORD should be an error")
	}
}

func TestConfigAuthEnabledWithPassword(t *testing.T) {
	t.Setenv("AUTH_ENABLED", "true")
	t.Setenv("ADMIN_PASSWORD", "hunter2")
	t.Setenv("ADMIN_USER", "")

	cfg, err := configFromEnv()
	if err != nil {
		t.Fatalf("configFromEnv: %v", err)
	}
	if !cfg.AuthEnabled {
		t.Error("auth should be enabled")
	}
	if cfg.AdminUser != "admin" || cfg.AdminPassword != "hunter2" {
		t.Errorf("credentials = %q/%q", cfg.AdminUser, cfg.AdminPassword)
	}
}

func TestConfigInvalidAuthBool(t *testing.T) {
	t.Setenv("AUTH_ENABLED", "yes please")

	if _, err := configFromEnv(); err == nil {
		t.Fatal("invalid AUTH_ENABLED should be an error")
	}
}

func TestConfigAllowedHostsParsing(t *testing.T) {
	t.Setenv("AUTH_ENABLED", "")
	t.Setenv("ADMIN_PASSWORD", "")
	t.Setenv("ALLOWED_HOSTS", " App.Example , ,nas.example ")

	cfg, err := configFromEnv()
	if err != nil {
		t.Fatalf("configFromEnv: %v", err)
	}
	if len(cfg.AllowedHosts) != 2 || cfg.AllowedHosts[0] != "app.example" || cfg.AllowedHosts[1] != "nas.example" {
		t.Errorf("AllowedHosts = %#v", cfg.AllowedHosts)
	}
}

func TestBasicAuth(t *testing.T) {
	app, _ := newTestApp(t)
	app.AuthEnabled = true
	app.AdminUser = "admin"
	app.AdminPassword = "correct horse battery staple"
	handler := app.routes()

	noCreds := serve(t, handler, httptest.NewRequest(http.MethodGet, "/api/hosts", nil))
	if noCreds.Code != http.StatusUnauthorized {
		t.Fatalf("request without credentials = %d, want 401", noCreds.Code)
	}
	if got := noCreds.Header().Get("WWW-Authenticate"); !strings.Contains(got, `Basic realm="Homelab Mapper"`) {
		t.Errorf("WWW-Authenticate = %q", got)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/hosts", nil)
	req.SetBasicAuth("admin", "wrong")
	if rec := serve(t, handler, req); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong password = %d, want 401", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/hosts", nil)
	req.SetBasicAuth("nobody", "correct horse battery staple")
	if rec := serve(t, handler, req); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong user = %d, want 401", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/hosts", nil)
	req.SetBasicAuth("admin", "correct horse battery staple")
	if rec := serve(t, handler, req); rec.Code != http.StatusOK {
		t.Errorf("correct credentials = %d, want 200", rec.Code)
	}

	health := serve(t, handler, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if health.Code != http.StatusOK {
		t.Errorf("/healthz without credentials = %d, want 200", health.Code)
	}
	if strings.TrimSpace(health.Body.String()) != "ok" {
		t.Errorf("/healthz body = %q, want ok", health.Body.String())
	}
}

func TestAuthDisabledByDefault(t *testing.T) {
	app, _ := newTestApp(t)
	app.AdminPassword = "a-password-that-is-ignored"
	rec := serve(t, app.routes(), httptest.NewRequest(http.MethodGet, "/api/hosts", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("auth-disabled request = %d, want 200", rec.Code)
	}
}

func TestAuthThrottle(t *testing.T) {
	app, _ := newTestApp(t)
	app.AuthEnabled = true
	app.AdminUser = "admin"
	app.AdminPassword = "secret"
	handler := app.routes()

	for i := 0; i < authFailureLimit; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/hosts", nil)
		req.SetBasicAuth("admin", "wrong")
		if rec := serve(t, handler, req); rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d = %d, want 401", i+1, rec.Code)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/api/hosts", nil)
	req.SetBasicAuth("admin", "wrong")
	rec := serve(t, handler, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("attempt after limit = %d, want 429 (body %q)", rec.Code, rec.Body.String())
	}
	retryAfter, err := strconv.Atoi(rec.Header().Get("Retry-After"))
	if err != nil || retryAfter < 1 {
		t.Errorf("Retry-After = %q, want a positive number of seconds", rec.Header().Get("Retry-After"))
	}

	// Even correct credentials are refused while the client is throttled.
	req = httptest.NewRequest(http.MethodGet, "/api/hosts", nil)
	req.SetBasicAuth("admin", "secret")
	if rec := serve(t, handler, req); rec.Code != http.StatusTooManyRequests {
		t.Errorf("correct credentials while throttled = %d, want 429", rec.Code)
	}

	// A different client is unaffected.
	req = httptest.NewRequest(http.MethodGet, "/api/hosts", nil)
	req.RemoteAddr = "198.51.100.7:5555"
	req.SetBasicAuth("admin", "secret")
	if rec := serve(t, handler, req); rec.Code != http.StatusOK {
		t.Errorf("different client = %d, want 200", rec.Code)
	}
}

func TestAllowedHosts(t *testing.T) {
	app, _ := newTestApp(t)
	app.AllowedHosts = []string{"app.example", "nas.example"}
	handler := app.routes()

	req := httptest.NewRequest(http.MethodGet, "/api/hosts", nil)
	req.Host = "evil.example"
	if rec := serve(t, handler, req); rec.Code != http.StatusMisdirectedRequest {
		t.Errorf("wrong host = %d, want 421", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/hosts", nil)
	req.Host = "APP.example:8080"
	if rec := serve(t, handler, req); rec.Code != http.StatusOK {
		t.Errorf("allowed host (case + port) = %d, want 200", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Host = "evil.example"
	if rec := serve(t, handler, req); rec.Code != http.StatusOK {
		t.Errorf("/healthz on wrong host = %d, want 200", rec.Code)
	}
}

func TestCrossOriginPostRejected(t *testing.T) {
	app, db := newTestApp(t)
	handler := app.routes()
	body := hostBody("Agent", "https://agent.example", "tok")

	req := httptest.NewRequest(http.MethodPost, "/api/hosts", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := serve(t, handler, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("cross-site POST status = %d, want 403 (body %q)", rec.Code, rec.Body.String())
	}
	if got := countRows(t, db, "SELECT COUNT(*) FROM hosts"); got != 0 {
		t.Fatalf("cross-site POST created %d hosts", got)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/hosts", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec = serve(t, handler, req)
	if rec.Code != http.StatusCreated {
		t.Errorf("same-origin POST status = %d, want 201 (body %q)", rec.Code, rec.Body.String())
	}
}

func TestCrossOriginDeleteAndTrustRejected(t *testing.T) {
	app, db := newTestApp(t)
	handler := app.routes()
	id := insertHost(t, db, "Agent", "https://agent.example", "tok")
	if _, err := db.Exec("UPDATE hosts SET pending_fingerprint = 'AA:BB' WHERE id = ?", id); err != nil {
		t.Fatalf("setting pending fingerprint: %v", err)
	}

	req := httptest.NewRequest(http.MethodDelete, "/api/hosts?id="+strconv.Itoa(id), nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	if rec := serve(t, handler, req); rec.Code != http.StatusForbidden {
		t.Errorf("cross-site DELETE = %d, want 403", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/hosts/trust?id="+strconv.Itoa(id),
		strings.NewReader(`{"fingerprint":"AA:BB"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	if rec := serve(t, handler, req); rec.Code != http.StatusForbidden {
		t.Errorf("cross-site trust = %d, want 403", rec.Code)
	}

	if got := countRows(t, db, "SELECT COUNT(*) FROM hosts"); got != 1 {
		t.Errorf("cross-site requests removed the host: %d remain", got)
	}
	var fingerprint, pending string
	if err := db.QueryRow("SELECT cert_fingerprint, pending_fingerprint FROM hosts WHERE id = ?", id).
		Scan(&fingerprint, &pending); err != nil {
		t.Fatalf("reading host: %v", err)
	}
	if fingerprint != "" || pending != "AA:BB" {
		t.Errorf("cross-site trust changed pin state: cert=%q pending=%q", fingerprint, pending)
	}
}

func TestAnonymousRequestsDoNotCountTowardThrottle(t *testing.T) {
	app, _ := newTestApp(t)
	app.AuthEnabled = true
	app.AdminUser = "admin"
	app.AdminPassword = "secret"
	handler := app.routes()

	// A browser that has not been prompted yet sends no Authorization header.
	// Those requests must not consume the failure budget.
	for i := 0; i < authFailureLimit*2; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/hosts", nil)
		rec := serve(t, handler, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("anonymous request %d = %d, want 401 (body %q)", i+1, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("WWW-Authenticate"); !strings.Contains(got, `Basic realm="Homelab Mapper"`) {
			t.Fatalf("anonymous request %d WWW-Authenticate = %q", i+1, got)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/api/hosts", nil)
	req.SetBasicAuth("admin", "secret")
	if rec := serve(t, handler, req); rec.Code != http.StatusOK {
		t.Fatalf("correct credentials after anonymous requests = %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
}

func TestSuccessfulLoginDoesNotResetThrottle(t *testing.T) {
	app, _ := newTestApp(t)
	app.AuthEnabled = true
	app.AdminUser = "admin"
	app.AdminPassword = "secret"
	handler := app.routes()

	failure := func() int {
		req := httptest.NewRequest(http.MethodGet, "/api/hosts", nil)
		req.SetBasicAuth("admin", "wrong")
		return serve(t, handler, req).Code
	}
	success := func() int {
		req := httptest.NewRequest(http.MethodGet, "/api/hosts", nil)
		req.SetBasicAuth("admin", "secret")
		return serve(t, handler, req).Code
	}

	// Stop one attempt short of the limit.
	for i := 0; i < authFailureLimit-1; i++ {
		if code := failure(); code != http.StatusUnauthorized {
			t.Fatalf("failure %d = %d, want 401", i+1, code)
		}
	}

	// A successful login must not give the client a fresh budget.
	if code := success(); code != http.StatusOK {
		t.Fatalf("correct credentials = %d, want 200", code)
	}
	// This is the tenth failure, still answered normally...
	if code := failure(); code != http.StatusUnauthorized {
		t.Fatalf("tenth failure = %d, want 401 (success must not reset the count)", code)
	}
	// ...and the next attempt is throttled.
	if code := failure(); code != http.StatusTooManyRequests {
		t.Fatalf("failure past the limit = %d, want 429 (success must not reset the count)", code)
	}
}

func TestAuthThrottleReservesAttempts(t *testing.T) {
	throttle := newAuthThrottle()
	now := time.Now()

	for i := 0; i < authFailureLimit; i++ {
		if _, ok := throttle.allow("client", now); !ok {
			t.Fatalf("attempt %d denied, want allowed", i+1)
		}
	}
	if _, ok := throttle.allow("client", now); ok {
		t.Fatal("attempt past the limit allowed before any failure was recorded")
	}
}

func TestThrottleGroupsIPv6ByPrefix(t *testing.T) {
	app, _ := newTestApp(t)
	app.AuthEnabled = true
	app.AdminUser = "admin"
	app.AdminPassword = "secret"
	handler := app.routes()

	for i := 0; i < authFailureLimit; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/hosts", nil)
		// Rotating addresses and ports within the same /64.
		req.RemoteAddr = fmt.Sprintf("[2001:db8:1:2::%x]:%d", i+1, 40000+i)
		req.SetBasicAuth("admin", "wrong")
		if rec := serve(t, handler, req); rec.Code != http.StatusUnauthorized {
			t.Fatalf("failure %d from same /64 = %d, want 401", i+1, rec.Code)
		}
	}

	// Another address in the same /64 shares the bucket.
	req := httptest.NewRequest(http.MethodGet, "/api/hosts", nil)
	req.RemoteAddr = "[2001:db8:1:2:ffff::99]:1234"
	req.SetBasicAuth("admin", "secret")
	if rec := serve(t, handler, req); rec.Code != http.StatusTooManyRequests {
		t.Errorf("same /64 correct credentials = %d, want 429", rec.Code)
	}

	// A different /64 is unaffected.
	req = httptest.NewRequest(http.MethodGet, "/api/hosts", nil)
	req.RemoteAddr = "[2001:db8:1:3::1]:1234"
	req.SetBasicAuth("admin", "secret")
	if rec := serve(t, handler, req); rec.Code != http.StatusOK {
		t.Errorf("different /64 correct credentials = %d, want 200", rec.Code)
	}
}

func TestAuthThrottleEvictsOldestWhenFull(t *testing.T) {
	throttle := newAuthThrottle()
	throttle.maxEntries = 2
	now := time.Now()

	throttle.allow("a", now)
	throttle.allow("b", now.Add(time.Second))
	throttle.allow("c", now.Add(2*time.Second))

	throttle.mu.Lock()
	defer throttle.mu.Unlock()
	if len(throttle.entries) != 2 {
		t.Fatalf("throttle holds %d entries, want 2", len(throttle.entries))
	}
	if _, ok := throttle.entries["a"]; ok {
		t.Error("oldest entry was not evicted")
	}
	for _, client := range []string{"b", "c"} {
		if _, ok := throttle.entries[client]; !ok {
			t.Errorf("entry %q was evicted instead of the oldest", client)
		}
	}
}

func TestAuthThrottlePrunesExpiredBeforeEvicting(t *testing.T) {
	throttle := newAuthThrottle()
	throttle.maxEntries = 2
	now := time.Now()

	throttle.allow("expired", now.Add(-authFailureWindow-time.Minute))
	throttle.allow("live", now)
	throttle.allow("new", now.Add(time.Second))

	throttle.mu.Lock()
	defer throttle.mu.Unlock()
	if _, ok := throttle.entries["expired"]; ok {
		t.Error("expired entry was not pruned")
	}
	for _, client := range []string{"live", "new"} {
		if _, ok := throttle.entries[client]; !ok {
			t.Errorf("entry %q missing", client)
		}
	}
}

func TestAllowedHostsNormalization(t *testing.T) {
	app, _ := newTestApp(t)
	app.AllowedHosts = parseAllowedHosts("[::1], localhost:8080 ,Mapper.LAN.")
	handler := app.routes()

	want := []string{"::1", "localhost", "mapper.lan"}
	if len(app.AllowedHosts) != len(want) {
		t.Fatalf("AllowedHosts = %#v, want %#v", app.AllowedHosts, want)
	}
	for i := range want {
		if app.AllowedHosts[i] != want[i] {
			t.Errorf("AllowedHosts[%d] = %q, want %q", i, app.AllowedHosts[i], want[i])
		}
	}

	for _, host := range []string{"[::1]:8080", "localhost:8080", "mapper.lan"} {
		req := httptest.NewRequest(http.MethodGet, "/api/hosts", nil)
		req.Host = host
		if rec := serve(t, handler, req); rec.Code != http.StatusOK {
			t.Errorf("Host %q = %d, want 200", host, rec.Code)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/api/hosts", nil)
	req.Host = "other.lan"
	if rec := serve(t, handler, req); rec.Code != http.StatusMisdirectedRequest {
		t.Errorf("unlisted Host = %d, want 421", rec.Code)
	}
}
