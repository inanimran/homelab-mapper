package main

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func hostColumn(t *testing.T, db *sql.DB, column string) (exists, notNull bool, defaultValue string) {
	t.Helper()
	rows, err := db.Query("PRAGMA table_info(hosts)")
	if err != nil {
		t.Fatalf("reading hosts schema: %v", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			cid      int
			name     string
			ctype    string
			nullFlag int
			dflt     sql.NullString
			pk       int
		)
		if err := rows.Scan(&cid, &name, &ctype, &nullFlag, &dflt, &pk); err != nil {
			t.Fatalf("scanning hosts schema: %v", err)
		}
		if name == column {
			return true, nullFlag == 1, dflt.String
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterating hosts schema: %v", err)
	}
	return false, false, ""
}

func requireStringColumn(t *testing.T, db *sql.DB, column string) {
	t.Helper()
	exists, notNull, dflt := hostColumn(t, db, column)
	if !exists {
		t.Fatalf("%s column missing", column)
	}
	if !notNull {
		t.Errorf("%s column should be NOT NULL", column)
	}
	if dflt != "''" {
		t.Errorf("%s default = %q, want ''", column, dflt)
	}
}

func TestMigrationsFreshAndIdempotent(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "fresh.db")

	db, err := initDB(dbPath)
	if err != nil {
		t.Fatalf("initializing database: %v", err)
	}
	if got := countRows(t, db, "SELECT COUNT(*) FROM migrations"); got != 7 {
		t.Errorf("expected 7 migrations after fresh init, got %d", got)
	}

	for _, column := range []string{"cert_fingerprint", "pending_fingerprint", "hostname", "os", "platform", "arch"} {
		requireStringColumn(t, db, column)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("closing first database handle: %v", err)
	}

	db2, err := initDB(dbPath)
	if err != nil {
		t.Fatalf("re-initializing database: %v", err)
	}
	defer db2.Close()
	if got := countRows(t, db2, "SELECT COUNT(*) FROM migrations"); got != 7 {
		t.Errorf("expected 7 migrations after re-running initDB, got %d", got)
	}
}

// TestMigrationUpgradeFromV3 builds a database exactly as the old server left
// it (migrations 1-3 recorded) and verifies migrations 4 through 7 apply
// without losing data.
func TestMigrationUpgradeFromV3(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "old-v3.db")

	old, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("opening old database: %v", err)
	}
	statements := []string{
		`CREATE TABLE migrations (id INTEGER PRIMARY KEY, name TEXT)`,
		`INSERT INTO migrations (id, name) VALUES
			(1, 'baseline_schema'),
			(2, 'add_host_extended_metrics'),
			(3, 'add_container_resource_metrics')`,
		`CREATE TABLE hosts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT,
			url TEXT,
			token TEXT,
			last_seen DATETIME,
			uptime INTEGER DEFAULT 0,
			cpu_usage REAL DEFAULT 0,
			mem_total INTEGER DEFAULT 0,
			mem_used INTEGER DEFAULT 0,
			mem_percent REAL DEFAULT 0,
			status TEXT DEFAULT 'offline',
			cpu_cores INTEGER DEFAULT 0,
			disk_total INTEGER DEFAULT 0,
			disk_used INTEGER DEFAULT 0
		)`,
		`CREATE TABLE containers (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			host_id INTEGER,
			container_id TEXT,
			names TEXT,
			image TEXT,
			state TEXT,
			status_str TEXT,
			ports TEXT,
			memory_usage INTEGER DEFAULT 0,
			cpu_usage REAL DEFAULT 0
		)`,
		`INSERT INTO hosts (name, url, token, status, cpu_cores)
			VALUES ('legacy-host', 'https://legacy.example', 'legacy-token', 'online', 4)`,
		`INSERT INTO containers (host_id, container_id, names, image, state, status_str, ports)
			VALUES (1, 'abc123', '/legacy', 'nginx:latest', 'running', 'Up 2 days', '80:80')`,
	}
	for _, stmt := range statements {
		if _, err := old.Exec(stmt); err != nil {
			_ = old.Close()
			t.Fatalf("building old v3 database with %q: %v", stmt, err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatalf("closing old database: %v", err)
	}

	db, err := initDB(dbPath)
	if err != nil {
		t.Fatalf("upgrading database: %v", err)
	}
	defer db.Close()

	requireStringColumn(t, db, "cert_fingerprint")
	requireStringColumn(t, db, "pending_fingerprint")
	requireStringColumn(t, db, "hostname")

	var name, url, token, status string
	if err := db.QueryRow("SELECT name, url, token, status FROM hosts WHERE id = 1").
		Scan(&name, &url, &token, &status); err != nil {
		t.Fatalf("reading legacy host: %v", err)
	}
	if name != "legacy-host" || url != "https://legacy.example" || token != "legacy-token" || status != "online" {
		t.Errorf("legacy host data changed: name=%q url=%q token=%q status=%q", name, url, token, status)
	}

	var containerName string
	if err := db.QueryRow("SELECT names FROM containers WHERE host_id = 1").Scan(&containerName); err != nil {
		t.Fatalf("reading legacy container: %v", err)
	}
	if containerName != "/legacy" {
		t.Errorf("legacy container data changed: %q", containerName)
	}

	if got := countRows(t, db, "SELECT COUNT(*) FROM migrations"); got != 7 {
		t.Errorf("expected 7 migrations after upgrade, got %d", got)
	}
	var migrationName string
	if err := db.QueryRow("SELECT name FROM migrations WHERE id = 4").Scan(&migrationName); err != nil {
		t.Fatalf("reading migration 4: %v", err)
	}
	if migrationName != "add_host_cert_fingerprint" {
		t.Errorf("migration 4 name = %q", migrationName)
	}
	if err := db.QueryRow("SELECT name FROM migrations WHERE id = 5").Scan(&migrationName); err != nil {
		t.Fatalf("reading migration 5: %v", err)
	}
	if migrationName != "add_host_identity_and_pending_fingerprint" {
		t.Errorf("migration 5 name = %q", migrationName)
	}
	if err := db.QueryRow("SELECT name FROM migrations WHERE id = 6").Scan(&migrationName); err != nil {
		t.Fatalf("reading migration 6: %v", err)
	}
	if migrationName != "normalize_host_urls" {
		t.Errorf("migration 6 name = %q", migrationName)
	}
	if err := db.QueryRow("SELECT name FROM migrations WHERE id = 7").Scan(&migrationName); err != nil {
		t.Fatalf("reading migration 7: %v", err)
	}
	if migrationName != "add_host_arch" {
		t.Errorf("migration 7 name = %q", migrationName)
	}
}

// TestMigrationUpgradeFromV4 builds a database at the previous schema version
// (migration 4 recorded) and verifies migration 5 applies cleanly.
func TestMigrationUpgradeFromV4(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "old-v4.db")

	old, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("opening old database: %v", err)
	}
	statements := []string{
		`CREATE TABLE migrations (id INTEGER PRIMARY KEY, name TEXT)`,
		`INSERT INTO migrations (id, name) VALUES
			(1, 'baseline_schema'),
			(2, 'add_host_extended_metrics'),
			(3, 'add_container_resource_metrics'),
			(4, 'add_host_cert_fingerprint')`,
		`CREATE TABLE hosts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT,
			url TEXT,
			token TEXT,
			last_seen DATETIME,
			uptime INTEGER DEFAULT 0,
			cpu_usage REAL DEFAULT 0,
			mem_total INTEGER DEFAULT 0,
			mem_used INTEGER DEFAULT 0,
			mem_percent REAL DEFAULT 0,
			status TEXT DEFAULT 'offline',
			cpu_cores INTEGER DEFAULT 0,
			disk_total INTEGER DEFAULT 0,
			disk_used INTEGER DEFAULT 0,
			cert_fingerprint TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE containers (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			host_id INTEGER,
			container_id TEXT,
			names TEXT,
			image TEXT,
			state TEXT,
			status_str TEXT,
			ports TEXT,
			memory_usage INTEGER DEFAULT 0,
			cpu_usage REAL DEFAULT 0
		)`,
		`INSERT INTO hosts (name, url, token, status, cert_fingerprint)
			VALUES ('pinned-host', 'https://pinned.example', 'tok', 'online', 'AA:BB:CC')`,
	}
	for _, stmt := range statements {
		if _, err := old.Exec(stmt); err != nil {
			_ = old.Close()
			t.Fatalf("building old v4 database with %q: %v", stmt, err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatalf("closing old database: %v", err)
	}

	db, err := initDB(dbPath)
	if err != nil {
		t.Fatalf("upgrading database: %v", err)
	}
	defer db.Close()

	for _, column := range []string{"pending_fingerprint", "hostname", "os", "platform", "arch"} {
		requireStringColumn(t, db, column)
	}

	var fingerprint, pending, hostname string
	if err := db.QueryRow("SELECT cert_fingerprint, pending_fingerprint, hostname FROM hosts WHERE id = 1").
		Scan(&fingerprint, &pending, &hostname); err != nil {
		t.Fatalf("reading upgraded host: %v", err)
	}
	if fingerprint != "AA:BB:CC" {
		t.Errorf("cert_fingerprint = %q, want existing pin preserved", fingerprint)
	}
	if pending != "" || hostname != "" {
		t.Errorf("new columns not initialised to empty: pending=%q hostname=%q", pending, hostname)
	}

	if got := countRows(t, db, "SELECT COUNT(*) FROM migrations"); got != 7 {
		t.Errorf("expected 7 migrations after upgrade, got %d", got)
	}
}

// TestMigrationUpgradeFromV6 builds a database at the schema version before
// host architecture was stored (migrations 1-6 recorded) and verifies migration
// 7 adds a NOT NULL arch column defaulting to an empty string without touching
// existing rows.
func TestMigrationUpgradeFromV6(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "old-v6.db")

	old, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("opening old database: %v", err)
	}
	statements := []string{
		`CREATE TABLE migrations (id INTEGER PRIMARY KEY, name TEXT)`,
		`INSERT INTO migrations (id, name) VALUES
			(1, 'baseline_schema'),
			(2, 'add_host_extended_metrics'),
			(3, 'add_container_resource_metrics'),
			(4, 'add_host_cert_fingerprint'),
			(5, 'add_host_identity_and_pending_fingerprint'),
			(6, 'normalize_host_urls')`,
		`CREATE TABLE hosts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT,
			url TEXT,
			token TEXT,
			last_seen DATETIME,
			uptime INTEGER DEFAULT 0,
			cpu_usage REAL DEFAULT 0,
			mem_total INTEGER DEFAULT 0,
			mem_used INTEGER DEFAULT 0,
			mem_percent REAL DEFAULT 0,
			status TEXT DEFAULT 'offline',
			cpu_cores INTEGER DEFAULT 0,
			disk_total INTEGER DEFAULT 0,
			disk_used INTEGER DEFAULT 0,
			cert_fingerprint TEXT NOT NULL DEFAULT '',
			pending_fingerprint TEXT NOT NULL DEFAULT '',
			hostname TEXT NOT NULL DEFAULT '',
			os TEXT NOT NULL DEFAULT '',
			platform TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE containers (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			host_id INTEGER,
			container_id TEXT,
			names TEXT,
			image TEXT,
			state TEXT,
			status_str TEXT,
			ports TEXT,
			memory_usage INTEGER DEFAULT 0,
			cpu_usage REAL DEFAULT 0
		)`,
		`INSERT INTO hosts (name, url, token, status, cert_fingerprint, hostname, os, platform)
			VALUES ('v6-host', 'https://v6.example', 'tok', 'online', 'AA:BB:CC', 'v6host', 'linux', 'debian')`,
	}
	for _, stmt := range statements {
		if _, err := old.Exec(stmt); err != nil {
			_ = old.Close()
			t.Fatalf("building old v6 database with %q: %v", stmt, err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatalf("closing old database: %v", err)
	}

	db, err := initDB(dbPath)
	if err != nil {
		t.Fatalf("upgrading database: %v", err)
	}
	defer db.Close()

	requireStringColumn(t, db, "arch")

	var hostname, osName, platform, arch string
	if err := db.QueryRow("SELECT hostname, os, platform, arch FROM hosts WHERE id = 1").
		Scan(&hostname, &osName, &platform, &arch); err != nil {
		t.Fatalf("reading upgraded host: %v", err)
	}
	if hostname != "v6host" || osName != "linux" || platform != "debian" {
		t.Errorf("existing identity changed: hostname=%q os=%q platform=%q", hostname, osName, platform)
	}
	if arch != "" {
		t.Errorf("arch = %q, want empty default for a pre-v7 row", arch)
	}

	if got := countRows(t, db, "SELECT COUNT(*) FROM migrations"); got != 7 {
		t.Errorf("expected 7 migrations after upgrade, got %d", got)
	}
	var migrationName string
	if err := db.QueryRow("SELECT name FROM migrations WHERE id = 7").Scan(&migrationName); err != nil {
		t.Fatalf("reading migration 7: %v", err)
	}
	if migrationName != "add_host_arch" {
		t.Errorf("migration 7 name = %q", migrationName)
	}
}

// TestMigrationNormalizesLegacyHostURLs builds a pre-v4 database whose host
// URL has mixed case and a trailing slash. Migration 6 must rewrite it so a
// newly added host with the canonical spelling collides instead of duplicating.
func TestMigrationNormalizesLegacyHostURLs(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy-urls.db")

	old, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("opening old database: %v", err)
	}
	statements := []string{
		`CREATE TABLE migrations (id INTEGER PRIMARY KEY, name TEXT)`,
		`INSERT INTO migrations (id, name) VALUES
			(1, 'baseline_schema'),
			(2, 'add_host_extended_metrics'),
			(3, 'add_container_resource_metrics')`,
		`CREATE TABLE hosts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT,
			url TEXT,
			token TEXT,
			last_seen DATETIME,
			uptime INTEGER DEFAULT 0,
			cpu_usage REAL DEFAULT 0,
			mem_total INTEGER DEFAULT 0,
			mem_used INTEGER DEFAULT 0,
			mem_percent REAL DEFAULT 0,
			status TEXT DEFAULT 'offline',
			cpu_cores INTEGER DEFAULT 0,
			disk_total INTEGER DEFAULT 0,
			disk_used INTEGER DEFAULT 0
		)`,
		`CREATE TABLE containers (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			host_id INTEGER,
			container_id TEXT,
			names TEXT,
			image TEXT,
			state TEXT,
			status_str TEXT,
			ports TEXT,
			memory_usage INTEGER DEFAULT 0,
			cpu_usage REAL DEFAULT 0
		)`,
		`INSERT INTO hosts (name, url, token) VALUES ('legacy-case', 'https://MyHost.lan:8443/', 'tok')`,
		`INSERT INTO hosts (name, url, token) VALUES ('unparseable', '::not a url', 'tok')`,
	}
	for _, stmt := range statements {
		if _, err := old.Exec(stmt); err != nil {
			_ = old.Close()
			t.Fatalf("building old database with %q: %v", stmt, err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatalf("closing old database: %v", err)
	}

	db, err := initDB(dbPath)
	if err != nil {
		t.Fatalf("upgrading database: %v", err)
	}
	defer db.Close()

	var url string
	if err := db.QueryRow("SELECT url FROM hosts WHERE name = 'legacy-case'").Scan(&url); err != nil {
		t.Fatalf("reading migrated url: %v", err)
	}
	if url != "https://myhost.lan:8443" {
		t.Errorf("migrated url = %q, want %q", url, "https://myhost.lan:8443")
	}

	// Rows that do not parse must be left alone rather than block the upgrade.
	if err := db.QueryRow("SELECT url FROM hosts WHERE name = 'unparseable'").Scan(&url); err != nil {
		t.Fatalf("reading unparseable url: %v", err)
	}
	if url != "::not a url" {
		t.Errorf("unparseable url = %q, want untouched", url)
	}

	app := &App{DB: db, DisableBackgroundPoll: true}
	req := httptest.NewRequest(http.MethodPost, "/api/hosts",
		strings.NewReader(hostBody("Agent", "https://myhost.lan:8443", "tok")))
	req.Header.Set("Content-Type", "application/json")
	rec := serve(t, app.routes(), req)
	if rec.Code != http.StatusConflict {
		t.Errorf("adding normalized duplicate = %d, want 409 (body %q)", rec.Code, rec.Body.String())
	}
	if got := countRows(t, db, "SELECT COUNT(*) FROM hosts"); got != 2 {
		t.Errorf("hosts after duplicate add = %d, want 2", got)
	}
}
