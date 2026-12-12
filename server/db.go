package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// Models

type Host struct {
	ID              int       `json:"id"`
	Name            string    `json:"name"`
	URL             string    `json:"url"`
	Token           string    `json:"-"` // never exposed through the API
	LastSeen        time.Time `json:"last_seen"`
	Uptime          uint64    `json:"uptime"`
	CPUUsage        float64   `json:"cpu_usage"`
	CPUCores        int       `json:"cpu_cores"`
	MemTotal        uint64    `json:"mem_total"`
	MemUsed         uint64    `json:"mem_used"`
	MemPct          float64   `json:"mem_percent"`
	DiskTotal       uint64    `json:"disk_total"`
	DiskUsed        uint64    `json:"disk_used"`
	Status          string    `json:"status"`
	CertFingerprint string    `json:"cert_fingerprint"`
	// PendingFingerprint holds the certificate an agent presented when it did
	// not match the pinned one. It is cleared once an operator trusts it.
	PendingFingerprint string `json:"pending_fingerprint"`
	Hostname           string `json:"hostname"`
	OS                 string `json:"os"`
	Platform           string `json:"platform"`
	Arch               string `json:"arch"`
}

type HostWithDetails struct {
	Host
	Containers []Container `json:"containers"`
}

type Container struct {
	ID          int     `json:"-"`
	HostID      int     `json:"host_id"`
	ContainerID string  `json:"container_id"`
	Names       string  `json:"names"`
	Image       string  `json:"image"`
	State       string  `json:"state"`
	StatusStr   string  `json:"status_str"`
	Ports       string  `json:"ports"`
	MemoryUsage uint64  `json:"memory_usage"`
	CPUUsage    float64 `json:"cpu_usage"`
}

// Agent response structure
type AgentSystemInfo struct {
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

type AgentContainerInfo struct {
	ID          string   `json:"id"`
	Names       []string `json:"names"`
	Image       string   `json:"image"`
	State       string   `json:"state"`
	Status      string   `json:"status"`
	Ports       []string `json:"ports"`
	MemoryUsage uint64   `json:"memory_usage"`
	CPUUsage    float64  `json:"cpu_usage"`
}

type AgentMetricsResponse struct {
	System     AgentSystemInfo      `json:"system"`
	Containers []AgentContainerInfo `json:"containers"`
}

const (
	statusOnline       = "online"
	statusOffline      = "offline"
	statusCertMismatch = "cert_mismatch"
	statusUnauthorized = "unauthorized"
)

// App holds the shared server state.
type App struct {
	DB *sql.DB

	// AuthEnabled turns HTTP Basic authentication on. It is controlled by the
	// AUTH_ENABLED environment variable, not by whether a password is set.
	AuthEnabled   bool
	AdminUser     string
	AdminPassword string

	// AllowedHosts, when non-empty, is the set of accepted Host header values
	// (lowercase, without ports). Requests for any other host get a 421.
	AllowedHosts []string

	// Ctx is the root context used for background work started by handlers.
	Ctx context.Context

	// DisableBackgroundPoll is set by tests so adding a host does not kick off
	// a network poll against a fake URL.
	DisableBackgroundPoll bool

	// TrustPollTimeout bounds the poll the trust handler runs before it
	// answers; zero means trustPollTimeout. Tests shorten it.
	TrustPollTimeout time.Duration

	throttle *authThrottle

	pollWG sync.WaitGroup
}

func runMigrations(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS migrations (id INTEGER PRIMARY KEY, name TEXT)`); err != nil {
		return fmt.Errorf("create migrations table: %w", err)
	}

	type migration struct {
		id    int
		name  string
		stmts []string
		// apply runs after stmts inside the same transaction. It is used by
		// migrations that rewrite data and therefore need Go.
		apply func(*sql.Tx) error
	}
	steps := []migration{
		{1, "baseline_schema", []string{
			`CREATE TABLE IF NOT EXISTS hosts (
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
				status TEXT DEFAULT 'offline'
			)`,
			`CREATE TABLE IF NOT EXISTS containers (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				host_id INTEGER,
				container_id TEXT,
				names TEXT,
				image TEXT,
				state TEXT,
				status_str TEXT,
				ports TEXT
			)`,
		}, nil},
		{2, "add_host_extended_metrics", []string{
			`ALTER TABLE hosts ADD COLUMN cpu_cores INTEGER DEFAULT 0`,
			`ALTER TABLE hosts ADD COLUMN disk_total INTEGER DEFAULT 0`,
			`ALTER TABLE hosts ADD COLUMN disk_used INTEGER DEFAULT 0`,
		}, nil},
		{3, "add_container_resource_metrics", []string{
			`ALTER TABLE containers ADD COLUMN memory_usage INTEGER DEFAULT 0`,
			`ALTER TABLE containers ADD COLUMN cpu_usage REAL DEFAULT 0`,
		}, nil},
		{4, "add_host_cert_fingerprint", []string{
			`ALTER TABLE hosts ADD COLUMN cert_fingerprint TEXT NOT NULL DEFAULT ''`,
		}, nil},
		{5, "add_host_identity_and_pending_fingerprint", []string{
			`ALTER TABLE hosts ADD COLUMN pending_fingerprint TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE hosts ADD COLUMN hostname TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE hosts ADD COLUMN os TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE hosts ADD COLUMN platform TEXT NOT NULL DEFAULT ''`,
		}, nil},
		{6, "normalize_host_urls", nil, normalizeHostURLs},
		{7, "add_host_arch", []string{
			`ALTER TABLE hosts ADD COLUMN arch TEXT NOT NULL DEFAULT ''`,
		}, nil},
	}

	for _, step := range steps {
		var exists int
		if err := db.QueryRow("SELECT COUNT(*) FROM migrations WHERE id = ?", step.id).Scan(&exists); err != nil {
			return fmt.Errorf("check migration %d: %w", step.id, err)
		}
		if exists > 0 {
			continue
		}

		tx, err := db.Begin()
		if err != nil {
			return fmt.Errorf("begin migration %d: %w", step.id, err)
		}
		for _, stmt := range step.stmts {
			if _, err := tx.Exec(stmt); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("apply migration %d (%s): %w", step.id, step.name, err)
			}
		}
		if step.apply != nil {
			if err := step.apply(tx); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("apply migration %d (%s): %w", step.id, step.name, err)
			}
		}
		if _, err := tx.Exec("INSERT INTO migrations (id, name) VALUES (?, ?)", step.id, step.name); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record migration %d: %w", step.id, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %d: %w", step.id, err)
		}
		slog.Info("applied migration", "id", step.id, "name", step.name)
	}
	return nil
}

// normalizeHostURLs rewrites stored host URLs into the canonical form used by
// validation so mixed-case or trailing-slash rows dedupe against new adds.
func normalizeHostURLs(tx *sql.Tx) error {
	rows, err := tx.Query("SELECT id, url FROM hosts")
	if err != nil {
		return fmt.Errorf("read host urls: %w", err)
	}

	type hostURL struct {
		id  int
		url string
	}
	var hosts []hostURL
	for rows.Next() {
		var h hostURL
		if err := rows.Scan(&h.id, &h.url); err != nil {
			rows.Close()
			return fmt.Errorf("scan host url: %w", err)
		}
		hosts = append(hosts, h)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return fmt.Errorf("iterate host urls: %w", err)
	}

	// Rows are updated one by one inside the migration's transaction. Rows
	// that do not parse are skipped: the poller already rejects them, and a
	// broken URL must not block the upgrade.
	for _, h := range hosts {
		normalized, err := normalizeHostURL(h.url)
		if err != nil || normalized == h.url {
			continue
		}
		if _, err := tx.Exec("UPDATE hosts SET url = ? WHERE id = ?", normalized, h.id); err != nil {
			return fmt.Errorf("normalize url for host %d: %w", h.id, err)
		}
	}
	return nil
}

func initDB(dbPath string) (*sql.DB, error) {
	dsn := dbPath + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database %q: %w", dbPath, err)
	}
	// A single connection serializes all writes, which is the simplest correct
	// choice for modernc.org/sqlite in WAL mode.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := runMigrations(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("run migrations on %q: %w", dbPath, err)
	}

	return db, nil
}

func (a *App) setHostStatus(id int, status string) error {
	if _, err := a.DB.Exec("UPDATE hosts SET status = ? WHERE id = ?", status, id); err != nil {
		return fmt.Errorf("set host %d status %q: %w", id, status, err)
	}
	return nil
}

// recordCertMismatch persists the certificate an agent presented while keeping
// the previously pinned fingerprint. Operators can inspect pending_fingerprint
// and accept it through POST /api/hosts/trust. The update only applies while
// expected is still the pinned fingerprint, so a slow poll cannot clobber a pin
// that was trusted in the meantime.
func (a *App) recordCertMismatch(id int, expected, observed string) error {
	res, err := a.DB.Exec(
		"UPDATE hosts SET status = ?, pending_fingerprint = ? WHERE id = ? AND cert_fingerprint = ?",
		statusCertMismatch, observed, id, expected)
	if err != nil {
		return fmt.Errorf("record certificate mismatch for host %d: %w", id, err)
	}
	updated, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("read affected rows recording mismatch for host %d: %w", id, err)
	}
	if updated == 0 {
		// The pin changed while the poll was in flight (e.g. an operator
		// trusted the new certificate); this stale observation is irrelevant.
		return nil
	}
	slog.Warn("agent certificate does not match pinned fingerprint",
		"host_id", id, "expected_fingerprint", expected, "observed_fingerprint", observed)
	return nil
}

// updateHostStatus persists a full metrics snapshot (online) or just a status
// change. Metrics, container rows and the initial certificate pin are written
// in one transaction so a failed poll never leaves a partially updated host
// behind. expectedFingerprint is the pin the poll verified against (empty when
// the host had no pin when the poll started) and observedFingerprint is the
// leaf certificate the agent presented. Both are ignored for status-only
// updates.
func (a *App) updateHostStatus(id int, status string, metrics *AgentMetricsResponse, expectedFingerprint, observedFingerprint string) error {
	if status != statusOnline || metrics == nil {
		return a.setHostStatus(id, status)
	}

	tx, err := a.DB.Begin()
	if err != nil {
		return fmt.Errorf("begin host update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Stale-poll guard: a poll that started with a pinned certificate must not
	// write anything when the pin changed while it was in flight. The operator
	// may have trusted a new certificate, or another poll may have rotated the
	// pin; in either case this poll's snapshot belongs to the old trust anchor
	// and is discarded rather than reported as a mismatch.
	if expectedFingerprint != "" {
		var pinned string
		err := tx.QueryRow("SELECT cert_fingerprint FROM hosts WHERE id = ?", id).Scan(&pinned)
		if errors.Is(err, sql.ErrNoRows) {
			// Deleted while the poll was in flight. Roll back silently.
			return nil
		}
		if err != nil {
			return fmt.Errorf("re-read certificate pin for host %d: %w", id, err)
		}
		if !strings.EqualFold(pinned, expectedFingerprint) {
			return nil
		}
	}

	// Trust-on-first-use: pin the observed certificate only if the host had no
	// pin when this poll started. Doing the conditional update inside the
	// transaction closes the race where a pin is written between target load
	// and commit.
	if observedFingerprint != "" && expectedFingerprint == "" {
		res, err := tx.Exec(
			"UPDATE hosts SET cert_fingerprint = ? WHERE id = ? AND cert_fingerprint = ''",
			observedFingerprint, id)
		if err != nil {
			return fmt.Errorf("pin certificate for host %d: %w", id, err)
		}
		updated, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("read affected rows pinning host %d: %w", id, err)
		}
		if updated == 0 {
			var pinned string
			err := tx.QueryRow("SELECT cert_fingerprint FROM hosts WHERE id = ?", id).Scan(&pinned)
			if errors.Is(err, sql.ErrNoRows) {
				// Deleted while the poll was in flight. Roll back silently.
				return nil
			}
			if err != nil {
				return fmt.Errorf("re-read certificate pin for host %d: %w", id, err)
			}
			if !strings.EqualFold(pinned, observedFingerprint) {
				// Another poll or an operator changed the pin while this poll
				// was in flight. Discard the snapshot and surface the mismatch.
				_ = tx.Rollback()
				return a.recordCertMismatch(id, pinned, observedFingerprint)
			}
		}
	}

	res, err := tx.Exec(`
		UPDATE hosts
		SET last_seen = ?, uptime = ?, cpu_usage = ?, cpu_cores = ?, mem_total = ?, mem_used = ?, mem_percent = ?,
		    disk_total = ?, disk_used = ?, status = ?, pending_fingerprint = '',
		    hostname = ?, os = ?, platform = ?, arch = ?
		WHERE id = ?`,
		time.Now().UTC(), metrics.System.Uptime, metrics.System.CPUUsage, metrics.System.CPUCores,
		metrics.System.MemTotal, metrics.System.MemUsed, metrics.System.MemPct,
		metrics.System.DiskTotal, metrics.System.DiskUsed, statusOnline,
		metrics.System.Hostname, metrics.System.OS, metrics.System.Platform, metrics.System.Arch, id)
	if err != nil {
		return fmt.Errorf("update host %d metrics: %w", id, err)
	}
	updated, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("read affected rows updating host %d: %w", id, err)
	}
	if updated == 0 {
		// Deleted mid-poll: roll back without touching containers.
		return nil
	}

	if _, err := tx.Exec("DELETE FROM containers WHERE host_id = ?", id); err != nil {
		return fmt.Errorf("clear containers for host %d: %w", id, err)
	}

	stmt, err := tx.Prepare(`
		INSERT INTO containers (host_id, container_id, names, image, state, status_str, ports, memory_usage, cpu_usage)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("prepare container insert: %w", err)
	}
	defer stmt.Close()

	for _, c := range metrics.Containers {
		names := ""
		if len(c.Names) > 0 {
			names = c.Names[0]
		}
		ports := strings.Join(c.Ports, ", ")
		if _, err := stmt.Exec(id, c.ID, names, c.Image, c.State, c.Status, ports, c.MemoryUsage, c.CPUUsage); err != nil {
			return fmt.Errorf("insert container %q for host %d: %w", c.ID, id, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit host %d update: %w", id, err)
	}
	return nil
}
