package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// contentSecurityPolicy keeps style-src strict: there is no 'unsafe-inline', so
// the UI only touches styles through CSSOM. fonts.googleapis.com serves the
// Inter and JetBrains Mono stylesheets; fonts.gstatic.com serves the font files.
const contentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self' https://fonts.googleapis.com; font-src https://fonts.gstatic.com; img-src 'self' data: https://cdn.jsdelivr.net; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/hosts", a.getHostsHandler)
	mux.HandleFunc("POST /api/hosts", a.addHostHandler)
	mux.HandleFunc("DELETE /api/hosts", a.deleteHostHandler)
	mux.HandleFunc("POST /api/hosts/trust", a.trustHostHandler)
	mux.HandleFunc("GET /healthz", a.healthHandler)
	mux.Handle("/", staticHandler())

	if a.throttle == nil {
		a.throttle = newAuthThrottle()
	}

	// Order, outermost first: security headers, cross-origin protection, Host
	// allowlist, then authentication.
	handler := a.requireAuth(mux)
	handler = a.restrictHosts(handler)
	cop := http.NewCrossOriginProtection()
	return securityHeaders(cop.Handler(handler))
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		next.ServeHTTP(w, r)
	})
}

func (a *App) requireAuth(next http.Handler) http.Handler {
	if !a.AuthEnabled {
		return next
	}
	expectedUser := a.AdminUser
	if expectedUser == "" {
		expectedUser = "admin"
	}
	throttle := a.throttle
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}

		client := clientKey(r.RemoteAddr)
		now := time.Now()

		// A request with no Authorization header is a browser prompting for
		// credentials, not a failed attempt, so it does not count toward the
		// throttle. Only requests that actually carried credentials do.
		if r.Header.Get("Authorization") == "" {
			w.Header().Set("WWW-Authenticate", `Basic realm="Homelab Mapper"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		// Reserve the attempt before the credentials are checked so a parallel
		// burst cannot all slip past the limit check. A failed attempt keeps
		// its reservation, a successful one releases it.
		if retryAfter, allowed := throttle.allow(client, now); !allowed {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds(retryAfter)))
			http.Error(w, "too many failed authentication attempts", http.StatusTooManyRequests)
			return
		}

		user, password, ok := r.BasicAuth()
		userOK := constantTimeEqual(user, expectedUser)
		passwordOK := constantTimeEqual(password, a.AdminPassword)
		if !ok || !userOK || !passwordOK {
			w.Header().Set("WWW-Authenticate", `Basic realm="Homelab Mapper"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		throttle.release(client)
		next.ServeHTTP(w, r)
	})
}

// restrictHosts rejects requests whose Host header is not in AllowedHosts,
// which mitigates DNS rebinding now that authentication is optional. /healthz
// stays reachable for container health checks regardless of the host used.
func (a *App) restrictHosts(next http.Handler) http.Handler {
	if len(a.AllowedHosts) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		host := normalizeHost(r.Host)
		for _, allowed := range a.AllowedHosts {
			if strings.EqualFold(host, allowed) {
				next.ServeHTTP(w, r)
				return
			}
		}
		http.Error(w, "misdirected request: host not allowed", http.StatusMisdirectedRequest)
	})
}

// normalizeHost lowercases a host, strips a port and IPv6 brackets, and drops
// a trailing dot. It is applied to both ALLOWED_HOSTS entries and request Host
// headers so equivalent spellings compare equal.
func normalizeHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	return strings.TrimSuffix(host, ".")
}

// constantTimeEqual hashes both values first so differing lengths do not leak
// through timing.
func constantTimeEqual(a, b string) bool {
	aHash := sha256.Sum256([]byte(a))
	bHash := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(aHash[:], bHash[:]) == 1
}

const (
	authFailureLimit  = 10
	authFailureWindow = 5 * time.Minute
	authPruneInterval = time.Minute

	// authThrottleMaxEntries bounds the throttle's memory use. An attacker
	// spraying failures from many IPv6 /64s must not grow the map without
	// limit.
	authThrottleMaxEntries = 10000
)

// authThrottle tracks failed Basic auth attempts per client so a single
// source cannot brute-force the password at full speed.
type authThrottle struct {
	mu         sync.Mutex
	entries    map[string]*authFailureEntry
	lastPrune  time.Time
	maxEntries int
}

type authFailureEntry struct {
	count       int
	windowStart time.Time
}

func newAuthThrottle() *authThrottle {
	return &authThrottle{
		entries:    make(map[string]*authFailureEntry),
		maxEntries: authThrottleMaxEntries,
	}
}

// allow reports whether client may attempt authentication now and, if not, how
// long it must wait. The attempt is reserved against the client's failure
// budget before the credentials are checked, so a burst of parallel guesses
// cannot all pass the check before any failure is recorded. A failed attempt
// keeps its reservation; a successful one gives it back with release, so only
// failures accumulate and they simply expire with the window. The only
// residual race is that a request already in flight when the limit is reached
// still gets its credentials checked.
func (t *authThrottle) allow(client string, now time.Time) (time.Duration, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(now)

	entry := t.entries[client]
	if entry != nil && now.Sub(entry.windowStart) >= authFailureWindow {
		delete(t.entries, client)
		entry = nil
	}
	if entry == nil {
		t.makeRoomLocked(now)
		entry = &authFailureEntry{windowStart: now}
		t.entries[client] = entry
	}
	if entry.count >= authFailureLimit {
		return entry.windowStart.Add(authFailureWindow).Sub(now), false
	}
	entry.count++ // reserved until release, or kept as a recorded failure
	return 0, true
}

// release gives back the reservation made by allow after the credentials were
// accepted. It must not clear failures recorded earlier in the window: a
// success is not a reason to hand an attacker a fresh budget.
func (t *authThrottle) release(client string) {
	t.mu.Lock()
	defer t.mu.Unlock()

	entry := t.entries[client]
	if entry == nil {
		return
	}
	entry.count--
	if entry.count <= 0 {
		delete(t.entries, client)
	}
}

// makeRoomLocked guarantees space for one new entry. It first drops expired
// entries; if the map is still at its cap it evicts the oldest window.
func (t *authThrottle) makeRoomLocked(now time.Time) {
	maxEntries := t.maxEntries
	if maxEntries <= 0 {
		maxEntries = authThrottleMaxEntries
	}
	if len(t.entries) < maxEntries {
		return
	}
	for client, entry := range t.entries {
		if now.Sub(entry.windowStart) >= authFailureWindow {
			delete(t.entries, client)
		}
	}
	if len(t.entries) < maxEntries {
		return
	}

	var oldestClient string
	var oldestStart time.Time
	for client, entry := range t.entries {
		if oldestClient == "" || entry.windowStart.Before(oldestStart) {
			oldestClient = client
			oldestStart = entry.windowStart
		}
	}
	delete(t.entries, oldestClient)
}

// pruneLocked drops expired entries at most once per authPruneInterval.
func (t *authThrottle) pruneLocked(now time.Time) {
	if now.Sub(t.lastPrune) < authPruneInterval {
		return
	}
	t.lastPrune = now
	for client, entry := range t.entries {
		if now.Sub(entry.windowStart) >= authFailureWindow {
			delete(t.entries, client)
		}
	}
}

// clientKey buckets a client address. IPv4 uses the full address; IPv6 uses
// its /64 prefix because a single host typically controls that whole prefix
// and could otherwise rotate through addresses to dodge the throttle.
func clientKey(remoteAddr string) string {
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return remoteAddr
	}
	addr = addr.Unmap()
	if addr.Is6() {
		if prefix, err := addr.Prefix(64); err == nil {
			return prefix.String()
		}
	}
	return addr.String()
}

func retryAfterSeconds(d time.Duration) int {
	seconds := int((d + time.Second - 1) / time.Second)
	if seconds < 1 {
		return 1
	}
	return seconds
}

func (a *App) healthHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "ok")
}

func (a *App) getHostsHandler(w http.ResponseWriter, r *http.Request) {
	hosts := make([]HostWithDetails, 0)

	rows, err := a.DB.Query(`
		SELECT id, name, url, last_seen, uptime, cpu_usage, cpu_cores, mem_total, mem_used,
		       mem_percent, disk_total, disk_used, status, cert_fingerprint,
		       pending_fingerprint, hostname, os, platform, arch
		FROM hosts
		ORDER BY name`)
	if err != nil {
		slog.Error("querying hosts failed", "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	for rows.Next() {
		var h HostWithDetails
		var lastSeen sql.NullTime
		if err := rows.Scan(&h.ID, &h.Name, &h.URL, &lastSeen, &h.Uptime, &h.CPUUsage,
			&h.CPUCores, &h.MemTotal, &h.MemUsed, &h.MemPct, &h.DiskTotal, &h.DiskUsed,
			&h.Status, &h.CertFingerprint, &h.PendingFingerprint, &h.Hostname, &h.OS, &h.Platform, &h.Arch); err != nil {
			rows.Close()
			slog.Error("scanning host row failed", "error", err)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
		if lastSeen.Valid {
			h.LastSeen = lastSeen.Time
		}
		hosts = append(hosts, h)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		slog.Error("iterating host rows failed", "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	rows.Close()

	// Load all containers at once and group them in memory.
	byHost := make(map[int][]Container)
	crows, err := a.DB.Query(`
		SELECT host_id, container_id, names, image, state, status_str, ports, memory_usage, cpu_usage
		FROM containers
		ORDER BY host_id, names`)
	if err != nil {
		slog.Error("querying containers failed", "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	for crows.Next() {
		var c Container
		if err := crows.Scan(&c.HostID, &c.ContainerID, &c.Names, &c.Image, &c.State, &c.StatusStr,
			&c.Ports, &c.MemoryUsage, &c.CPUUsage); err != nil {
			crows.Close()
			slog.Error("scanning container row failed", "error", err)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
		byHost[c.HostID] = append(byHost[c.HostID], c)
	}
	if err := crows.Err(); err != nil {
		crows.Close()
		slog.Error("iterating container rows failed", "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	crows.Close()

	for i := range hosts {
		if containers, ok := byHost[hosts[i].ID]; ok {
			hosts[i].Containers = containers
		} else {
			hosts[i].Containers = make([]Container, 0)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(hosts); err != nil {
		slog.Error("encoding hosts response failed", "error", err)
	}
}

type hostInput struct {
	Name  string `json:"name"`
	URL   string `json:"url"`
	Token string `json:"token"`
}

func (a *App) addHostHandler(w http.ResponseWriter, r *http.Request) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()

	var input hostInput
	if err := decoder.Decode(&input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	name, hostURL, token, err := validateHostInput(input)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Serialize the duplicate check with the insert so two concurrent requests
	// cannot both pass the check.
	tx, err := a.DB.Begin()
	if err != nil {
		slog.Error("beginning add-host transaction failed", "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	defer func() { _ = tx.Rollback() }()

	duplicate, err := hostURLExists(tx, hostURL)
	if err != nil {
		slog.Error("checking for duplicate host url failed", "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	if duplicate {
		http.Error(w, "host with this URL already exists", http.StatusConflict)
		return
	}

	res, err := tx.Exec("INSERT INTO hosts (name, url, token, status) VALUES (?, ?, ?, ?)",
		name, hostURL, token, statusOffline)
	if err != nil {
		slog.Error("inserting host failed", "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	id, err := res.LastInsertId()
	if err != nil {
		slog.Error("reading inserted host id failed", "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	if err := tx.Commit(); err != nil {
		slog.Error("committing new host failed", "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	if err := json.NewEncoder(w).Encode(map[string]int64{"id": id}); err != nil {
		slog.Error("encoding add-host response failed", "error", err)
	}

	a.pollAsync(int(id))
}

func validateHostInput(input hostInput) (string, string, string, error) {
	name := strings.TrimSpace(input.Name)
	if name == "" {
		return "", "", "", errors.New("name is required")
	}
	if utf8.RuneCountInString(name) > 100 {
		return "", "", "", errors.New("name must be at most 100 characters")
	}

	token := input.Token
	if token == "" {
		return "", "", "", errors.New("token is required")
	}
	if len(token) > 512 {
		return "", "", "", errors.New("token must be at most 512 characters")
	}
	for i := 0; i < len(token); i++ {
		if token[i] < 0x21 || token[i] > 0x7e {
			return "", "", "", errors.New("token must contain only printable ASCII characters and no spaces")
		}
	}

	rawURL := strings.TrimSpace(input.URL)
	if len(rawURL) > 2048 {
		return "", "", "", errors.New("url must be at most 2048 characters")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", "", "", errors.New("url is not a valid URL")
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return "", "", "", errors.New("url must use https")
	}
	if parsed.Hostname() == "" {
		return "", "", "", errors.New("url must include a host")
	}
	if parsed.User != nil {
		return "", "", "", errors.New("url must not include user credentials")
	}
	if parsed.ForceQuery || strings.Contains(rawURL, "?") {
		return "", "", "", errors.New("url must not include a query string")
	}
	if parsed.Fragment != "" || strings.Contains(rawURL, "#") {
		return "", "", "", errors.New("url must not include a fragment")
	}

	// Store a canonical form so differently-cased spellings of the same host
	// are caught by the duplicate check and the poller always sees one shape.
	hostURL, err := normalizeHostURL(rawURL)
	if err != nil {
		return "", "", "", errors.New("url is not a valid URL")
	}
	return name, hostURL, token, nil
}

// normalizeHostURL canonicalizes a host URL for storage and duplicate
// detection. The scheme and hostname are lowercased, an IPv6 zone identifier
// keeps its case (interface names are case-sensitive) and a root path loses
// its trailing slash. Any other path is preserved: validation currently allows
// a path prefix, and the poller appends /metrics to whatever is stored.
func normalizeHostURL(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return "", errors.New("url must include a scheme and host")
	}

	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = lowercaseURLHost(parsed.Host)
	if parsed.Path == "/" {
		parsed.Path = ""
		parsed.RawPath = ""
	}
	return parsed.String(), nil
}

// lowercaseURLHost lowercases the hostname in a URL host, which may carry IPv6
// brackets and a port, while preserving an IPv6 zone identifier.
func lowercaseURLHost(host string) string {
	i := strings.IndexByte(host, '%')
	if i < 0 {
		return strings.ToLower(host)
	}
	// The zone identifier runs from '%' to the closing bracket of the IPv6
	// literal, or to the end of the host when there is none.
	end := strings.IndexByte(host[i:], ']')
	if end < 0 {
		return strings.ToLower(host[:i]) + host[i:]
	}
	end += i
	return strings.ToLower(host[:i]) + host[i:end] + strings.ToLower(host[end:])
}

// hostURLExists reports whether a stored host already normalizes to hostURL.
// Comparing normalized forms keeps rows written before migration 6 (or by
// another path) from producing duplicates, while an IPv6 zone identifier stays
// case-sensitive.
func hostURLExists(tx *sql.Tx, hostURL string) (bool, error) {
	rows, err := tx.Query("SELECT url FROM hosts")
	if err != nil {
		return false, err
	}
	defer rows.Close()

	for rows.Next() {
		var stored string
		if err := rows.Scan(&stored); err != nil {
			return false, err
		}
		normalized, err := normalizeHostURL(stored)
		if err != nil {
			normalized = stored
		}
		if normalized == hostURL {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (a *App) deleteHostHandler(w http.ResponseWriter, r *http.Request) {
	id, ok := parseHostID(r)
	if !ok {
		http.Error(w, "invalid host id", http.StatusBadRequest)
		return
	}

	tx, err := a.DB.Begin()
	if err != nil {
		slog.Error("beginning delete transaction failed", "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec("DELETE FROM containers WHERE host_id = ?", id); err != nil {
		slog.Error("deleting host containers failed", "host_id", id, "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	res, err := tx.Exec("DELETE FROM hosts WHERE id = ?", id)
	if err != nil {
		slog.Error("deleting host failed", "host_id", id, "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	deleted, err := res.RowsAffected()
	if err != nil {
		slog.Error("reading deleted host count failed", "host_id", id, "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	if deleted == 0 {
		http.Error(w, "host not found", http.StatusNotFound)
		return
	}

	if err := tx.Commit(); err != nil {
		slog.Error("committing host deletion failed", "host_id", id, "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type trustInput struct {
	Fingerprint string `json:"fingerprint"`
}

// trustHostHandler accepts the certificate an agent is currently presenting.
// It only succeeds when the body fingerprint matches the pending fingerprint
// stored by a failed poll, so a malicious caller cannot pin an arbitrary
// certificate for a host that has not reported a mismatch.
func (a *App) trustHostHandler(w http.ResponseWriter, r *http.Request) {
	id, ok := parseHostID(r)
	if !ok {
		http.Error(w, "invalid host id", http.StatusBadRequest)
		return
	}

	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var input trustInput
	if err := decoder.Decode(&input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	tx, err := a.DB.Begin()
	if err != nil {
		slog.Error("beginning trust transaction failed", "host_id", id, "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	defer func() { _ = tx.Rollback() }()

	var pending string
	if err := tx.QueryRow("SELECT pending_fingerprint FROM hosts WHERE id = ?", id).Scan(&pending); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "host not found", http.StatusNotFound)
			return
		}
		slog.Error("reading pending fingerprint failed", "host_id", id, "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	if pending == "" || !strings.EqualFold(pending, input.Fingerprint) {
		http.Error(w, "fingerprint does not match the certificate the agent is presenting", http.StatusConflict)
		return
	}

	fingerprint := strings.ToUpper(input.Fingerprint)
	res, err := tx.Exec(`
		UPDATE hosts
		SET cert_fingerprint = ?, pending_fingerprint = '', status = ?
		WHERE id = ? AND pending_fingerprint = ?`,
		fingerprint, statusOffline, id, pending)
	if err != nil {
		slog.Error("storing trusted fingerprint failed", "host_id", id, "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	updated, err := res.RowsAffected()
	if err != nil {
		slog.Error("reading trusted host count failed", "host_id", id, "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	if updated == 0 {
		http.Error(w, "fingerprint does not match the certificate the agent is presenting", http.StatusConflict)
		return
	}
	if err := tx.Commit(); err != nil {
		slog.Error("committing trusted fingerprint failed", "host_id", id, "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}

	// Poll the agent before answering so the UI's refresh shows the host's
	// real state rather than the interim offline status written above. A
	// slow or unreachable agent only delays the reply by trustPollTimeout.
	// A poll cut off by that deadline (or by the client going away) records
	// nothing, so it is handed to a background poll instead of waiting for
	// the next tick; server shutdown is the one case left alone.
	if !a.DisableBackgroundPoll {
		timeout := a.TrustPollTimeout
		if timeout <= 0 {
			timeout = trustPollTimeout
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		a.pollHostByID(ctx, id)
		cutOff := ctx.Err() != nil
		cancel()
		if cutOff && (a.Ctx == nil || a.Ctx.Err() == nil) {
			a.pollAsync(id)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func parseHostID(r *http.Request) (int, bool) {
	id, err := strconv.Atoi(r.URL.Query().Get("id"))
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// staticHandler serves the embedded UI. Index.html is served for /, but other
// directories are 404s so the binary never exposes directory listings.
func staticHandler() http.Handler {
	sub, err := fs.Sub(publicFiles, "public")
	if err != nil {
		panic(err)
	}
	fileServer := http.FileServerFS(sub)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cleaned := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if cleaned != "" {
			if f, err := sub.Open(cleaned); err == nil {
				info, statErr := f.Stat()
				_ = f.Close()
				if statErr == nil && info.IsDir() {
					http.NotFound(w, r)
					return
				}
			}
		}
		fileServer.ServeHTTP(w, r)
	})
}
