package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGetHostsEmptyAndTokenHidden(t *testing.T) {
	app, db := newTestApp(t)
	handler := app.routes()

	empty := serve(t, handler, httptest.NewRequest(http.MethodGet, "/api/hosts", nil))
	if empty.Code != http.StatusOK {
		t.Fatalf("GET /api/hosts status = %d, want 200", empty.Code)
	}
	if got := strings.TrimSpace(empty.Body.String()); got != "[]" {
		t.Errorf("empty hosts response = %q, want []", got)
	}

	zetaID := insertHost(t, db, "Zeta", "https://zeta.example", "zeta-super-secret-token")
	insertHost(t, db, "Alpha", "https://alpha.example", "alpha-super-secret-token")
	if _, err := db.Exec(`INSERT INTO containers
		(host_id, container_id, names, image, state, status_str, ports)
		VALUES (?, 'c2', '/b', 'img:2', 'running', 'Up', '')`, zetaID); err != nil {
		t.Fatalf("inserting container: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO containers
		(host_id, container_id, names, image, state, status_str, ports)
		VALUES (?, 'c1', '/a', 'img:1', 'running', 'Up', '')`, zetaID); err != nil {
		t.Fatalf("inserting container: %v", err)
	}

	rec := serve(t, handler, httptest.NewRequest(http.MethodGet, "/api/hosts", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/hosts status = %d, want 200", rec.Code)
	}
	raw := rec.Body.String()
	if strings.Contains(raw, "super-secret-token") {
		t.Fatalf("response leaked a host token: %s", raw)
	}
	if strings.Contains(raw, `"token"`) {
		t.Fatalf("response includes a token field: %s", raw)
	}
	if !strings.Contains(raw, `"containers":[]`) {
		t.Errorf("host without containers should encode an empty array: %s", raw)
	}
	for _, field := range []string{`"pending_fingerprint":""`, `"hostname":""`, `"os":""`, `"platform":""`, `"arch":""`} {
		if !strings.Contains(raw, field) {
			t.Errorf("host response missing %s: %s", field, raw)
		}
	}

	hosts := decodeJSON[[]HostWithDetails](t, rec)
	if len(hosts) != 2 {
		t.Fatalf("expected 2 hosts, got %d", len(hosts))
	}
	if hosts[0].Name != "Alpha" || hosts[1].Name != "Zeta" {
		t.Errorf("hosts are not ordered by name: %q, %q", hosts[0].Name, hosts[1].Name)
	}
	if hosts[0].Containers == nil || len(hosts[0].Containers) != 0 {
		t.Errorf("Alpha should have an empty container list, got %#v", hosts[0].Containers)
	}
	if len(hosts[1].Containers) != 2 {
		t.Fatalf("expected 2 containers for Zeta, got %d", len(hosts[1].Containers))
	}
	if hosts[1].Containers[0].Names != "/a" || hosts[1].Containers[1].Names != "/b" {
		t.Errorf("containers are not ordered by name: %+v", hosts[1].Containers)
	}
	if hosts[1].Containers[0].HostID != zetaID {
		t.Errorf("container host_id = %d, want %d", hosts[1].Containers[0].HostID, zetaID)
	}
}

func TestGetHostsReturnsArch(t *testing.T) {
	app, db := newTestApp(t)
	id := insertHost(t, db, "Agent", "https://agent.example", "tok")
	if _, err := db.Exec("UPDATE hosts SET arch = ? WHERE id = ?", "amd64", id); err != nil {
		t.Fatalf("setting arch: %v", err)
	}

	rec := serve(t, app.routes(), httptest.NewRequest(http.MethodGet, "/api/hosts", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/hosts status = %d, want 200", rec.Code)
	}
	if raw := rec.Body.String(); !strings.Contains(raw, `"arch":"amd64"`) {
		t.Errorf("host response missing arch: %s", raw)
	}

	hosts := decodeJSON[[]HostWithDetails](t, rec)
	if len(hosts) != 1 {
		t.Fatalf("expected 1 host, got %d", len(hosts))
	}
	if hosts[0].Arch != "amd64" {
		t.Errorf("arch = %q, want amd64", hosts[0].Arch)
	}
}

func TestAddHostValidation(t *testing.T) {
	app, db := newTestApp(t)
	handler := app.routes()

	longURL := "https://example.com/" + strings.Repeat("a", 2048)
	oversized := hostBody("big", "https://example.com", strings.Repeat("t", 70*1024))

	tests := []struct {
		name        string
		body        string
		contentType string
		want        int
	}{
		{"invalid json", `{`, "application/json", http.StatusBadRequest},
		{"empty name", hostBody("   ", "https://example.com", "tok"), "application/json", http.StatusBadRequest},
		{"long name", hostBody(strings.Repeat("n", 101), "https://example.com", "tok"), "application/json", http.StatusBadRequest},
		{"101-rune name", hostBody(strings.Repeat("é", 101), "https://example.com", "tok"), "application/json", http.StatusBadRequest},
		{"ftp scheme", hostBody("host", "ftp://example.com", "tok"), "application/json", http.StatusBadRequest},
		{"http scheme", hostBody("host", "http://example.com", "tok"), "application/json", http.StatusBadRequest},
		{"missing host", hostBody("host", "https://", "tok"), "application/json", http.StatusBadRequest},
		{"port without hostname", hostBody("host", "https://:8443", "tok"), "application/json", http.StatusBadRequest},
		{"userinfo", hostBody("host", "https://user:pass@example.com", "tok"), "application/json", http.StatusBadRequest},
		{"query", hostBody("host", "https://example.com/?a=1", "tok"), "application/json", http.StatusBadRequest},
		{"bare query", hostBody("host", "https://x?", "tok"), "application/json", http.StatusBadRequest},
		{"fragment", hostBody("host", "https://example.com/#x", "tok"), "application/json", http.StatusBadRequest},
		{"bare fragment", hostBody("host", "https://x#", "tok"), "application/json", http.StatusBadRequest},
		{"missing token", hostBody("host", "https://example.com", ""), "application/json", http.StatusBadRequest},
		{"long token", hostBody("host", "https://example.com", strings.Repeat("t", 513)), "application/json", http.StatusBadRequest},
		{"token with crlf", hostBody("host", "https://example.com", "tok\r\nInjected: yes"), "application/json", http.StatusBadRequest},
		{"token with space", hostBody("host", "https://example.com", "two words"), "application/json", http.StatusBadRequest},
		{"token with control char", hostBody("host", "https://example.com", "tok\x01"), "application/json", http.StatusBadRequest},
		{"long url", hostBody("host", longURL, "tok"), "application/json", http.StatusBadRequest},
		{"unknown field", `{"name":"host","url":"https://example.com","token":"tok","extra":true}`, "application/json", http.StatusBadRequest},
		{"wrong content type", hostBody("host", "https://example.com", "tok"), "text/plain", http.StatusUnsupportedMediaType},
		{"missing content type", hostBody("host", "https://example.com", "tok"), "", http.StatusUnsupportedMediaType},
		{"oversized body", oversized, "application/json", http.StatusBadRequest},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/hosts", strings.NewReader(tc.body))
			if tc.contentType != "" {
				req.Header.Set("Content-Type", tc.contentType)
			}
			rec := serve(t, handler, req)
			if rec.Code != tc.want {
				t.Errorf("status = %d, want %d (body %q)", rec.Code, tc.want, rec.Body.String())
			}
		})
	}

	if got := countRows(t, db, "SELECT COUNT(*) FROM hosts"); got != 0 {
		t.Fatalf("invalid requests created %d hosts", got)
	}
}

func TestAddHostValid(t *testing.T) {
	app, db := newTestApp(t)

	req := httptest.NewRequest(http.MethodPost, "/api/hosts",
		strings.NewReader(hostBody("  My Agent  ", "https://agent.example/", "agent-token")))
	req.Header.Set("Content-Type", "application/json")
	rec := serve(t, app.routes(), req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %q)", rec.Code, rec.Body.String())
	}
	response := decodeJSON[map[string]int64](t, rec)
	id := int(response["id"])
	if id <= 0 {
		t.Fatalf("response id = %d", id)
	}

	var name, hostURL, token, status string
	if err := db.QueryRow("SELECT name, url, token, status FROM hosts WHERE id = ?", id).
		Scan(&name, &hostURL, &token, &status); err != nil {
		t.Fatalf("reading inserted host: %v", err)
	}
	if name != "My Agent" {
		t.Errorf("name = %q, want trimmed %q", name, "My Agent")
	}
	if hostURL != "https://agent.example" {
		t.Errorf("url = %q, want trailing slash trimmed", hostURL)
	}
	if token != "agent-token" {
		t.Errorf("token not stored")
	}
	if status != statusOffline {
		t.Errorf("new host status = %q, want offline", status)
	}
}

func TestNormalizeHostURL(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"mixed-case host", "https://MyHost.LAN:8443", "https://myhost.lan:8443"},
		{"trailing slash", "https://MyHost.lan:8443/", "https://myhost.lan:8443"},
		{"mixed-case scheme", "HTTPS://Agent.Example", "https://agent.example"},
		{"ipv6 zone keeps case", "https://[fe80::1%25enP1s0]:8443", "https://[fe80::1%25enP1s0]:8443"},
		{"ipv6 zone and host case", "https://[FE80::1%25enP1s0]:8443", "https://[fe80::1%25enP1s0]:8443"},
		{"path prefix preserved", "https://example.com/proxy/", "https://example.com/proxy/"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizeHostURL(tc.raw)
			if err != nil {
				t.Fatalf("normalizeHostURL(%q): %v", tc.raw, err)
			}
			if got != tc.want {
				t.Errorf("normalizeHostURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}

	for _, raw := range []string{"", "not a url", "://missing-scheme"} {
		if got, err := normalizeHostURL(raw); err == nil {
			t.Errorf("normalizeHostURL(%q) = %q, want an error", raw, got)
		}
	}
}

func TestAddHostDuplicateURL(t *testing.T) {
	app, db := newTestApp(t)
	handler := app.routes()

	post := func(rawURL string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/hosts",
			strings.NewReader(hostBody("Agent", rawURL, "tok")))
		req.Header.Set("Content-Type", "application/json")
		return serve(t, handler, req)
	}

	first := post("https://agent.example/")
	if first.Code != http.StatusCreated {
		t.Fatalf("first host status = %d, want 201 (body %q)", first.Code, first.Body.String())
	}
	second := post("https://agent.example")
	if second.Code != http.StatusConflict {
		t.Fatalf("duplicate host status = %d, want 409 (body %q)", second.Code, second.Body.String())
	}
	// Hostnames are case-insensitive, so a differently-cased spelling must
	// resolve to the same stored URL and collide.
	third := post("https://AGENT.Example/")
	if third.Code != http.StatusConflict {
		t.Fatalf("case-insensitive duplicate status = %d, want 409 (body %q)", third.Code, third.Body.String())
	}
	if got := countRows(t, db, "SELECT COUNT(*) FROM hosts"); got != 1 {
		t.Errorf("hosts after duplicate add = %d, want 1", got)
	}
}

func TestDeleteHost(t *testing.T) {
	app, db := newTestApp(t)
	handler := app.routes()
	id := insertHost(t, db, "Doomed", "https://doomed.example", "tok")
	if _, err := db.Exec("INSERT INTO containers (host_id, container_id, names) VALUES (?, 'c', '/c')", id); err != nil {
		t.Fatalf("inserting container: %v", err)
	}

	rec := serve(t, handler, httptest.NewRequest(http.MethodDelete, "/api/hosts?id="+strconv.Itoa(id), nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d, want 204 (body %q)", rec.Code, rec.Body.String())
	}
	if got := countRows(t, db, "SELECT COUNT(*) FROM hosts"); got != 0 {
		t.Errorf("hosts remaining = %d", got)
	}
	if got := countRows(t, db, "SELECT COUNT(*) FROM containers"); got != 0 {
		t.Errorf("containers remaining = %d", got)
	}

	for _, query := range []string{"", "?id=abc", "?id=0", "?id=-1"} {
		rec := serve(t, handler, httptest.NewRequest(http.MethodDelete, "/api/hosts"+query, nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("DELETE %q status = %d, want 400", query, rec.Code)
		}
	}

	rec = serve(t, handler, httptest.NewRequest(http.MethodDelete, "/api/hosts?id=12345", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("DELETE missing host status = %d, want 404", rec.Code)
	}
}

func trustRequest(t *testing.T, id int, fingerprint, contentType string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/hosts/trust?id="+strconv.Itoa(id),
		strings.NewReader(`{"fingerprint":`+strconv.Quote(fingerprint)+`}`))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return req
}

func TestTrustHostPendingFingerprint(t *testing.T) {
	app, db := newTestApp(t)
	handler := app.routes()
	id := insertHost(t, db, "Agent", "https://agent.example", "tok")
	if _, err := db.Exec("UPDATE hosts SET cert_fingerprint = '11:22:33', pending_fingerprint = 'AA:BB:CC', status = 'cert_mismatch' WHERE id = ?", id); err != nil {
		t.Fatalf("setting pending fingerprint: %v", err)
	}

	// Case-insensitive match; the stored pin is uppercase.
	rec := serve(t, handler, trustRequest(t, id, "aa:bb:cc", "application/json; charset=utf-8"))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("trust status = %d, want 204 (body %q)", rec.Code, rec.Body.String())
	}
	var fingerprint, pending, status string
	if err := db.QueryRow("SELECT cert_fingerprint, pending_fingerprint, status FROM hosts WHERE id = ?", id).
		Scan(&fingerprint, &pending, &status); err != nil {
		t.Fatalf("reading fingerprint: %v", err)
	}
	if fingerprint != "AA:BB:CC" {
		t.Errorf("fingerprint = %q, want uppercase AA:BB:CC", fingerprint)
	}
	if pending != "" {
		t.Errorf("pending fingerprint = %q, want cleared", pending)
	}
	if status != statusOffline {
		t.Errorf("status = %q, want offline until re-polled", status)
	}
}

// pendingTrustHost inserts a host whose pin no longer matches the agent at
// url and whose pending fingerprint is the cert that agent presents.
func pendingTrustHost(t *testing.T, app *App, server *httptest.Server) (int, string) {
	t.Helper()
	id := insertHost(t, app.DB, "Agent", server.URL, "tok")
	pending := certificateFingerprint(server.Certificate().Raw)
	if _, err := app.DB.Exec("UPDATE hosts SET cert_fingerprint = '11:22:33', pending_fingerprint = ?, status = 'cert_mismatch' WHERE id = ?", pending, id); err != nil {
		t.Fatalf("setting pending fingerprint: %v", err)
	}
	return id, pending
}

// enableTrustPoll lets the trust handler poll, with background polls tied to
// a context that is cancelled and drained when the test ends.
func enableTrustPoll(t *testing.T, app *App) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	app.Ctx = ctx
	app.DisableBackgroundPoll = false
	t.Cleanup(func() {
		cancel()
		app.pollWG.Wait()
	})
}

func hostStatus(t *testing.T, app *App, id int) string {
	t.Helper()
	var status string
	if err := app.DB.QueryRow("SELECT status FROM hosts WHERE id = ?", id).Scan(&status); err != nil {
		t.Fatalf("reading status: %v", err)
	}
	return status
}

func TestTrustHostPollsBeforeAnswering(t *testing.T) {
	agent := newFakeAgent(t, "tok", sampleMetrics())
	app, _ := newTestApp(t)
	enableTrustPoll(t, app)
	id, pending := pendingTrustHost(t, app, agent.server)

	rec := serve(t, app.routes(), trustRequest(t, id, pending, "application/json"))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("trust status = %d, want 204 (body %q)", rec.Code, rec.Body.String())
	}
	if status := hostStatus(t, app, id); status != statusOnline {
		t.Errorf("status right after trust = %q, want online", status)
	}
}

func TestTrustHostSlowAgentRepollsInBackground(t *testing.T) {
	var requests atomic.Int32
	release := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(sampleMetrics())
	}))
	defer server.Close()
	// Runs before server.Close, so no handler is still blocked on it.
	releaseOnce := func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}
	defer releaseOnce()

	app, _ := newTestApp(t)
	enableTrustPoll(t, app)
	app.TrustPollTimeout = 100 * time.Millisecond
	id, pending := pendingTrustHost(t, app, server)

	start := time.Now()
	rec := serve(t, app.routes(), trustRequest(t, id, pending, "application/json"))
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("trust took %v with a %v poll timeout", elapsed, app.TrustPollTimeout)
	}
	if rec.Code != http.StatusNoContent {
		t.Fatalf("trust status = %d, want 204 (body %q)", rec.Code, rec.Body.String())
	}
	if status := hostStatus(t, app, id); status != statusOffline {
		t.Errorf("status after a timed-out trust poll = %q, want offline", status)
	}

	// The cut-off poll is retried in the background; once the agent answers
	// it brings the host online.
	deadline := time.Now().Add(5 * time.Second)
	for requests.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("agent saw %d requests, want a background re-poll", requests.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	releaseOnce()
	app.pollWG.Wait()
	if status := hostStatus(t, app, id); status != statusOnline {
		t.Errorf("status after the background re-poll = %q, want online", status)
	}
}

func TestTrustHostWrongFingerprint(t *testing.T) {
	app, db := newTestApp(t)
	handler := app.routes()
	id := insertHost(t, db, "Agent", "https://agent.example", "tok")
	if _, err := db.Exec("UPDATE hosts SET cert_fingerprint = 'AA:BB', pending_fingerprint = 'CC:DD' WHERE id = ?", id); err != nil {
		t.Fatalf("setting pending fingerprint: %v", err)
	}

	rec := serve(t, handler, trustRequest(t, id, "EE:FF", "application/json"))
	if rec.Code != http.StatusConflict {
		t.Fatalf("trust wrong fingerprint = %d, want 409 (body %q)", rec.Code, rec.Body.String())
	}
	if got := strings.TrimSpace(rec.Body.String()); got != "fingerprint does not match the certificate the agent is presenting" {
		t.Errorf("conflict message = %q", got)
	}
	var fingerprint, pending string
	if err := db.QueryRow("SELECT cert_fingerprint, pending_fingerprint FROM hosts WHERE id = ?", id).
		Scan(&fingerprint, &pending); err != nil {
		t.Fatalf("reading fingerprint: %v", err)
	}
	if fingerprint != "AA:BB" || pending != "CC:DD" {
		t.Errorf("pin state changed: cert=%q pending=%q", fingerprint, pending)
	}
}

func TestTrustHostRequiresJSON(t *testing.T) {
	app, db := newTestApp(t)
	handler := app.routes()
	id := insertHost(t, db, "Agent", "https://agent.example", "tok")
	if _, err := db.Exec("UPDATE hosts SET pending_fingerprint = 'AA:BB' WHERE id = ?", id); err != nil {
		t.Fatalf("setting pending fingerprint: %v", err)
	}

	for _, contentType := range []string{"", "text/plain", "application/x-www-form-urlencoded"} {
		rec := serve(t, handler, trustRequest(t, id, "AA:BB", contentType))
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Errorf("trust with Content-Type %q = %d, want 415", contentType, rec.Code)
		}
	}
}

func TestTrustHostBadInput(t *testing.T) {
	app, db := newTestApp(t)
	handler := app.routes()
	id := insertHost(t, db, "Agent", "https://agent.example", "tok")
	if _, err := db.Exec("UPDATE hosts SET pending_fingerprint = 'AA:BB' WHERE id = ?", id); err != nil {
		t.Fatalf("setting pending fingerprint: %v", err)
	}

	for _, query := range []string{"", "?id=abc", "?id=0"} {
		rec := serve(t, handler, httptest.NewRequest(http.MethodPost, "/api/hosts/trust"+query, nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("trust %q status = %d, want 400", query, rec.Code)
		}
	}

	rec := serve(t, handler, trustRequest(t, 12345, "AA:BB", "application/json"))
	if rec.Code != http.StatusNotFound {
		t.Errorf("trust missing host status = %d, want 404", rec.Code)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/hosts/trust?id="+strconv.Itoa(id),
		strings.NewReader(`{"fingerprint":"AA:BB","extra":true}`))
	req.Header.Set("Content-Type", "application/json")
	if rec := serve(t, handler, req); rec.Code != http.StatusBadRequest {
		t.Errorf("trust with unknown field = %d, want 400", rec.Code)
	}
}

func TestTrustHostRequiresPendingFingerprint(t *testing.T) {
	app, db := newTestApp(t)
	handler := app.routes()
	id := insertHost(t, db, "Agent", "https://agent.example", "tok")

	// No pending fingerprint means the agent has not presented anything new.
	rec := serve(t, handler, trustRequest(t, id, "", "application/json"))
	if rec.Code != http.StatusConflict {
		t.Errorf("trust without pending fingerprint = %d, want 409", rec.Code)
	}
}

func TestSecurityHeaders(t *testing.T) {
	app, _ := newTestApp(t)
	handler := app.routes()

	for _, path := range []string{"/healthz", "/api/hosts"} {
		rec := serve(t, handler, httptest.NewRequest(http.MethodGet, path, nil))
		headers := rec.Header()
		if got := headers.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("%s X-Content-Type-Options = %q", path, got)
		}
		if got := headers.Get("Referrer-Policy"); got != "no-referrer" {
			t.Errorf("%s Referrer-Policy = %q", path, got)
		}
		if got := headers.Get("X-Frame-Options"); got != "DENY" {
			t.Errorf("%s X-Frame-Options = %q", path, got)
		}
		wantCSP := "default-src 'self'; script-src 'self'; style-src 'self' https://fonts.googleapis.com; font-src https://fonts.gstatic.com; img-src 'self' data: https://cdn.jsdelivr.net; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
		if got := headers.Get("Content-Security-Policy"); got != wantCSP {
			t.Errorf("%s Content-Security-Policy = %q", path, got)
		}
		if got := headers.Get("Strict-Transport-Security"); got != "" {
			t.Errorf("%s should not set Strict-Transport-Security, got %q", path, got)
		}
	}
}
