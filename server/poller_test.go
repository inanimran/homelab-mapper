package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type fakeAgent struct {
	server        *httptest.Server
	mu            sync.Mutex
	status        int
	requiredToken string
	metrics       AgentMetricsResponse
}

func newFakeAgent(t *testing.T, requiredToken string, metrics AgentMetricsResponse) *fakeAgent {
	t.Helper()
	agent := &fakeAgent{status: http.StatusOK, requiredToken: requiredToken, metrics: metrics}
	agent.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agent.mu.Lock()
		defer agent.mu.Unlock()

		if agent.status >= 300 && agent.status < 400 {
			w.Header().Set("Location", "/somewhere-else")
			w.WriteHeader(agent.status)
			return
		}
		if agent.status != http.StatusOK {
			w.WriteHeader(agent.status)
			return
		}
		if agent.requiredToken != "" && r.Header.Get("Authorization") != "Bearer "+agent.requiredToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(agent.metrics); err != nil {
			t.Errorf("encoding fake agent response: %v", err)
		}
	}))
	t.Cleanup(agent.server.Close)
	return agent
}

func (f *fakeAgent) setStatus(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = status
}

func (f *fakeAgent) setMetrics(metrics AgentMetricsResponse) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.metrics = metrics
}

func sampleMetrics() AgentMetricsResponse {
	return AgentMetricsResponse{
		System: AgentSystemInfo{
			Hostname:  "agent-1",
			OS:        "linux",
			Platform:  "Docker",
			Arch:      "arm64",
			Uptime:    3600,
			CPUUsage:  12.5,
			CPUCores:  8,
			MemTotal:  16 << 30,
			MemUsed:   4 << 30,
			MemPct:    25,
			DiskTotal: 500 << 30,
			DiskUsed:  50 << 30,
		},
		Containers: []AgentContainerInfo{
			{
				ID:          "container-1",
				Names:       []string{"/web"},
				Image:       "nginx:latest",
				State:       "running",
				Status:      "Up 2 hours",
				Ports:       []string{"80:80", "443:443"},
				MemoryUsage: 128 << 20,
				CPUUsage:    1.5,
			},
		},
	}
}

func TestPollPinsFingerprintAndStoresMetrics(t *testing.T) {
	agent := newFakeAgent(t, "agent-token", sampleMetrics())
	app, db := newTestApp(t)
	id := insertHost(t, db, "Agent", agent.server.URL, "agent-token")

	app.pollAllHosts(context.Background())

	var (
		status      string
		fingerprint string
		pending     string
		hostname    string
		osName      string
		platform    string
		arch        string
		lastSeen    sql.NullTime
		uptime      uint64
		cpuUsage    float64
		cpuCores    int
		memTotal    uint64
		memUsed     uint64
		memPct      float64
		diskTotal   uint64
		diskUsed    uint64
	)
	err := db.QueryRow(`SELECT status, cert_fingerprint, pending_fingerprint, hostname, os, platform, arch,
		last_seen, uptime, cpu_usage, cpu_cores,
		mem_total, mem_used, mem_percent, disk_total, disk_used FROM hosts WHERE id = ?`, id).
		Scan(&status, &fingerprint, &pending, &hostname, &osName, &platform, &arch, &lastSeen, &uptime, &cpuUsage, &cpuCores,
			&memTotal, &memUsed, &memPct, &diskTotal, &diskUsed)
	if err != nil {
		t.Fatalf("reading polled host: %v", err)
	}

	wantFingerprint := certificateFingerprint(agent.server.Certificate().Raw)
	if status != statusOnline {
		t.Errorf("status = %q, want online", status)
	}
	if fingerprint != wantFingerprint {
		t.Errorf("fingerprint = %q, want %q", fingerprint, wantFingerprint)
	}
	if pending != "" {
		t.Errorf("pending fingerprint = %q, want cleared", pending)
	}
	if hostname != "agent-1" || osName != "linux" || platform != "Docker" || arch != "arm64" {
		t.Errorf("host identity = hostname %q os %q platform %q arch %q", hostname, osName, platform, arch)
	}
	if !lastSeen.Valid {
		t.Error("last_seen was not stored")
	} else if time.Since(lastSeen.Time) > time.Minute || lastSeen.Time.After(time.Now().Add(time.Minute)) {
		t.Errorf("last_seen = %v, want a recent UTC timestamp", lastSeen.Time)
	} else if lastSeen.Time.Location() != time.UTC {
		t.Errorf("last_seen location = %v, want UTC", lastSeen.Time.Location())
	}
	if uptime != 3600 || cpuUsage != 12.5 || cpuCores != 8 || memTotal != 16<<30 ||
		memUsed != 4<<30 || memPct != 25 || diskTotal != 500<<30 || diskUsed != 50<<30 {
		t.Errorf("metrics not stored: uptime=%d cpu=%v cores=%d mem=%d/%d pct=%v disk=%d/%d",
			uptime, cpuUsage, cpuCores, memUsed, memTotal, memPct, diskUsed, diskTotal)
	}

	var (
		containerID string
		names       string
		image       string
		ports       string
		memory      uint64
		cpu         float64
	)
	if err := db.QueryRow(`SELECT container_id, names, image, ports, memory_usage, cpu_usage
		FROM containers WHERE host_id = ?`, id).
		Scan(&containerID, &names, &image, &ports, &memory, &cpu); err != nil {
		t.Fatalf("reading container: %v", err)
	}
	if containerID != "container-1" || names != "/web" || image != "nginx:latest" ||
		ports != "80:80, 443:443" || memory != 128<<20 || cpu != 1.5 {
		t.Errorf("container not stored: id=%q names=%q image=%q ports=%q mem=%d cpu=%v",
			containerID, names, image, ports, memory, cpu)
	}
}

// TestPollOlderAgentWithoutArchStoresEmpty covers an agent built before the
// arch field existed: the JSON omits it, so the column must stay empty rather
// than the poll failing.
func TestPollOlderAgentWithoutArchStoresEmpty(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"system":{"hostname":"old-agent","os":"linux","platform":"debian"},"containers":[]}`)
	}))
	defer server.Close()

	app, db := newTestApp(t)
	id := insertHost(t, db, "Agent", server.URL, "tok")

	app.pollAllHosts(context.Background())

	var status, hostname, arch string
	if err := db.QueryRow("SELECT status, hostname, arch FROM hosts WHERE id = ?", id).
		Scan(&status, &hostname, &arch); err != nil {
		t.Fatalf("reading polled host: %v", err)
	}
	if status != statusOnline {
		t.Errorf("status = %q, want online", status)
	}
	if hostname != "old-agent" {
		t.Errorf("hostname = %q, want old-agent", hostname)
	}
	if arch != "" {
		t.Errorf("arch = %q, want empty for an agent without the field", arch)
	}
}

func TestPollCertMismatchLeavesDataUntouched(t *testing.T) {
	agent := newFakeAgent(t, "agent-token", sampleMetrics())
	app, db := newTestApp(t)
	id := insertHost(t, db, "Agent", agent.server.URL, "agent-token")

	app.pollAllHosts(context.Background())

	// Pretend the last good snapshot had different values, then pin a fingerprint
	// that does not match the agent's certificate.
	if _, err := db.Exec("UPDATE hosts SET cpu_usage = 42.5, cpu_cores = 2 WHERE id = ?", id); err != nil {
		t.Fatalf("seeding sentinel metrics: %v", err)
	}
	wrongFingerprint := "DE:AD:BE:EF"
	if _, err := db.Exec("UPDATE hosts SET cert_fingerprint = ? WHERE id = ?", wrongFingerprint, id); err != nil {
		t.Fatalf("pinning wrong fingerprint: %v", err)
	}

	changed := sampleMetrics()
	changed.System.CPUCores = 99
	changed.Containers = []AgentContainerInfo{{ID: "other", Names: []string{"/other"}}}
	agent.setMetrics(changed)

	app.pollAllHosts(context.Background())

	var status, fingerprint, pending string
	var cpuUsage float64
	var cpuCores int
	if err := db.QueryRow("SELECT status, cert_fingerprint, pending_fingerprint, cpu_usage, cpu_cores FROM hosts WHERE id = ?", id).
		Scan(&status, &fingerprint, &pending, &cpuUsage, &cpuCores); err != nil {
		t.Fatalf("reading host after mismatch: %v", err)
	}
	if status != statusCertMismatch {
		t.Errorf("status = %q, want cert_mismatch", status)
	}
	if fingerprint != wrongFingerprint {
		t.Errorf("fingerprint = %q, want stored value untouched %q", fingerprint, wrongFingerprint)
	}
	wantPending := certificateFingerprint(agent.server.Certificate().Raw)
	if pending != wantPending {
		t.Errorf("pending fingerprint = %q, want observed %q", pending, wantPending)
	}
	if cpuUsage != 42.5 || cpuCores != 2 {
		t.Errorf("metrics changed after mismatch: cpu=%v cores=%d", cpuUsage, cpuCores)
	}

	var containerID string
	if err := db.QueryRow("SELECT container_id FROM containers WHERE host_id = ?", id).Scan(&containerID); err != nil {
		t.Fatalf("reading container after mismatch: %v", err)
	}
	if containerID != "container-1" {
		t.Errorf("container changed after mismatch: %q", containerID)
	}
}

func TestPollUnauthorized(t *testing.T) {
	agent := newFakeAgent(t, "right-token", sampleMetrics())
	app, db := newTestApp(t)
	id := insertHost(t, db, "Agent", agent.server.URL, "wrong-token")

	app.pollAllHosts(context.Background())

	var status, fingerprint string
	if err := db.QueryRow("SELECT status, cert_fingerprint FROM hosts WHERE id = ?", id).
		Scan(&status, &fingerprint); err != nil {
		t.Fatalf("reading host: %v", err)
	}
	if status != statusUnauthorized {
		t.Errorf("status = %q, want unauthorized", status)
	}
	if fingerprint != "" {
		t.Errorf("fingerprint = %q, want empty (no successful poll yet)", fingerprint)
	}
	if got := countRows(t, db, "SELECT COUNT(*) FROM containers WHERE host_id = ?", id); got != 0 {
		t.Errorf("unauthorized poll stored %d containers", got)
	}
}

func TestPollOffline(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := server.URL
	server.Close()

	app, db := newTestApp(t)
	id := insertHost(t, db, "Unreachable", url, "tok")

	app.pollAllHosts(context.Background())

	var status string
	if err := db.QueryRow("SELECT status FROM hosts WHERE id = ?", id).Scan(&status); err != nil {
		t.Fatalf("reading host: %v", err)
	}
	if status != statusOffline {
		t.Errorf("status = %q, want offline", status)
	}
}

func TestUpdateHostStatusReplacesContainersAtomically(t *testing.T) {
	app, db := newTestApp(t)
	id := insertHost(t, db, "Agent", "https://agent.example", "tok")

	first := sampleMetrics()
	first.Containers = []AgentContainerInfo{
		{ID: "a", Names: []string{"/a"}},
		{ID: "b", Names: []string{"/b"}},
	}
	if err := app.updateHostStatus(id, statusOnline, &first, "", ""); err != nil {
		t.Fatalf("first update: %v", err)
	}
	if got := countRows(t, db, "SELECT COUNT(*) FROM containers WHERE host_id = ?", id); got != 2 {
		t.Fatalf("containers after first update = %d, want 2", got)
	}

	second := sampleMetrics()
	second.System.CPUCores = 16
	second.Containers = []AgentContainerInfo{{ID: "c", Names: []string{"/c"}}}
	if err := app.updateHostStatus(id, statusOnline, &second, "", ""); err != nil {
		t.Fatalf("second update: %v", err)
	}
	if got := countRows(t, db, "SELECT COUNT(*) FROM containers WHERE host_id = ?", id); got != 1 {
		t.Errorf("containers after second update = %d, want 1", got)
	}
	var containerID string
	var cores int
	if err := db.QueryRow("SELECT container_id FROM containers WHERE host_id = ?", id).Scan(&containerID); err != nil {
		t.Fatalf("reading replacement container: %v", err)
	}
	if err := db.QueryRow("SELECT cpu_cores FROM hosts WHERE id = ?", id).Scan(&cores); err != nil {
		t.Fatalf("reading host cores: %v", err)
	}
	if containerID != "c" || cores != 16 {
		t.Errorf("second update not applied: container=%q cores=%d", containerID, cores)
	}

	// Force the next insert to fail and verify the whole update rolls back.
	if _, err := db.Exec(`CREATE TRIGGER fail_container BEFORE INSERT ON containers
		WHEN NEW.container_id = 'bad' BEGIN SELECT RAISE(ABORT, 'boom'); END`); err != nil {
		t.Fatalf("creating failure trigger: %v", err)
	}
	third := sampleMetrics()
	third.System.CPUCores = 32
	third.Containers = []AgentContainerInfo{
		{ID: "d", Names: []string{"/d"}},
		{ID: "bad", Names: []string{"/bad"}},
	}
	if err := app.updateHostStatus(id, statusOnline, &third, "", ""); err == nil {
		t.Fatal("expected the triggered update to fail")
	}
	if got := countRows(t, db, "SELECT COUNT(*) FROM containers WHERE host_id = ?", id); got != 1 {
		t.Errorf("containers after failed update = %d, want previous 1", got)
	}
	if err := db.QueryRow("SELECT container_id FROM containers WHERE host_id = ?", id).Scan(&containerID); err != nil {
		t.Fatalf("reading container after failed update: %v", err)
	}
	if err := db.QueryRow("SELECT cpu_cores FROM hosts WHERE id = ?", id).Scan(&cores); err != nil {
		t.Fatalf("reading cores after failed update: %v", err)
	}
	if containerID != "c" || cores != 16 {
		t.Errorf("failed update was not rolled back: container=%q cores=%d", containerID, cores)
	}
}

func TestPollDoesNotFollowRedirects(t *testing.T) {
	agent := newFakeAgent(t, "agent-token", sampleMetrics())
	agent.setStatus(http.StatusFound)
	app, db := newTestApp(t)
	id := insertHost(t, db, "Agent", agent.server.URL, "agent-token")

	app.pollAllHosts(context.Background())

	var status, fingerprint, pending string
	if err := db.QueryRow("SELECT status, cert_fingerprint, pending_fingerprint FROM hosts WHERE id = ?", id).
		Scan(&status, &fingerprint, &pending); err != nil {
		t.Fatalf("reading host: %v", err)
	}
	if status != statusOffline {
		t.Errorf("status after redirect = %q, want offline", status)
	}
	if fingerprint != "" || pending != "" {
		t.Errorf("redirect pinned a certificate: cert=%q pending=%q", fingerprint, pending)
	}
	if got := countRows(t, db, "SELECT COUNT(*) FROM containers WHERE host_id = ?", id); got != 0 {
		t.Errorf("redirect stored %d containers", got)
	}
}

func TestPollRejectsNonHTTPSHost(t *testing.T) {
	app, db := newTestApp(t)
	id := insertHost(t, db, "Legacy", "http://legacy.example:8080", "tok")

	app.pollAllHosts(context.Background())

	var status, fingerprint, pending string
	if err := db.QueryRow("SELECT status, cert_fingerprint, pending_fingerprint FROM hosts WHERE id = ?", id).
		Scan(&status, &fingerprint, &pending); err != nil {
		t.Fatalf("reading host: %v", err)
	}
	if status != statusOffline {
		t.Errorf("status = %q, want offline for a non-https host", status)
	}
	if fingerprint != "" || pending != "" {
		t.Errorf("non-https poll changed pins: cert=%q pending=%q", fingerprint, pending)
	}
}

func TestTOFUPinChangedDuringPollEndsCertMismatch(t *testing.T) {
	agent := newFakeAgent(t, "agent-token", sampleMetrics())
	app, db := newTestApp(t)
	id := insertHost(t, db, "Agent", agent.server.URL, "agent-token")

	// The poller loads targets before making any network calls. Pin a
	// different certificate after that load to simulate a concurrent poll or
	// operator action winning the race.
	targets, err := app.loadPollTargets()
	if err != nil {
		t.Fatalf("loading poll targets: %v", err)
	}
	if len(targets) != 1 {
		t.Fatalf("got %d poll targets, want 1", len(targets))
	}
	otherFingerprint := "DE:AD:BE:EF"
	if _, err := db.Exec("UPDATE hosts SET cert_fingerprint = ?, cpu_usage = 42.5 WHERE id = ?", otherFingerprint, id); err != nil {
		t.Fatalf("simulating concurrent pin: %v", err)
	}

	app.pollHost(context.Background(), targets[0])

	var status, fingerprint, pending string
	var cpuUsage float64
	if err := db.QueryRow("SELECT status, cert_fingerprint, pending_fingerprint, cpu_usage FROM hosts WHERE id = ?", id).
		Scan(&status, &fingerprint, &pending, &cpuUsage); err != nil {
		t.Fatalf("reading host after race: %v", err)
	}
	wantObserved := certificateFingerprint(agent.server.Certificate().Raw)
	if status != statusCertMismatch {
		t.Errorf("status = %q, want cert_mismatch", status)
	}
	if fingerprint != otherFingerprint {
		t.Errorf("fingerprint = %q, want concurrent pin %q unchanged", fingerprint, otherFingerprint)
	}
	if pending != wantObserved {
		t.Errorf("pending fingerprint = %q, want observed %q", pending, wantObserved)
	}
	if cpuUsage != 42.5 {
		t.Errorf("metrics from the losing poll were written: cpu_usage=%v", cpuUsage)
	}
	if got := countRows(t, db, "SELECT COUNT(*) FROM containers WHERE host_id = ?", id); got != 0 {
		t.Errorf("losing poll stored %d containers", got)
	}
}

func TestStaleCertMismatchAfterTrustIsIgnored(t *testing.T) {
	app, db := newTestApp(t)
	id := insertHost(t, db, "Agent", "https://agent.example", "tok")

	stalePin := "11:22:33"
	if _, err := db.Exec("UPDATE hosts SET cert_fingerprint = ?, status = ? WHERE id = ?", stalePin, statusOnline, id); err != nil {
		t.Fatalf("pinning stale fingerprint: %v", err)
	}

	// An operator trusts the new certificate while the old poll is in flight.
	trustedPin := "AA:BB:CC"
	if _, err := db.Exec("UPDATE hosts SET cert_fingerprint = ?, pending_fingerprint = '', status = ? WHERE id = ?",
		trustedPin, statusOffline, id); err != nil {
		t.Fatalf("simulating trust: %v", err)
	}

	// The slow poll now reports the mismatch it saw against the old pin. It
	// must not overwrite the pin that was trusted in the meantime.
	if err := app.recordCertMismatch(id, stalePin, "DE:AD:BE:EF"); err != nil {
		t.Fatalf("recordCertMismatch returned an error: %v", err)
	}

	var fingerprint, pending, status string
	if err := db.QueryRow("SELECT cert_fingerprint, pending_fingerprint, status FROM hosts WHERE id = ?", id).
		Scan(&fingerprint, &pending, &status); err != nil {
		t.Fatalf("reading host: %v", err)
	}
	if fingerprint != trustedPin {
		t.Errorf("fingerprint = %q, want trusted pin %q", fingerprint, trustedPin)
	}
	if pending != "" {
		t.Errorf("pending fingerprint = %q, want untouched empty value", pending)
	}
	if status != statusOffline {
		t.Errorf("status = %q, want untouched %q", status, statusOffline)
	}
}

// TestStaleSuccessfulPollAfterTrustIsIgnored reproduces the interleaving where
// a poll starts while pin A is trusted, the operator trusts pin B, and the
// poll then succeeds against A. The stale snapshot must not undo the trust.
func TestStaleSuccessfulPollAfterTrustIsIgnored(t *testing.T) {
	agent := newFakeAgent(t, "agent-token", sampleMetrics())
	app, db := newTestApp(t)
	id := insertHost(t, db, "Agent", agent.server.URL, "agent-token")

	oldPin := certificateFingerprint(agent.server.Certificate().Raw)
	if _, err := db.Exec("UPDATE hosts SET cert_fingerprint = ?, status = ?, cpu_usage = 42.5 WHERE id = ?",
		oldPin, statusOnline, id); err != nil {
		t.Fatalf("pinning old certificate: %v", err)
	}

	// The poll loads its target (and the pin it verifies against) before the
	// operator acts.
	targets, err := app.loadPollTargets()
	if err != nil {
		t.Fatalf("loading poll targets: %v", err)
	}
	if len(targets) != 1 {
		t.Fatalf("got %d poll targets, want 1", len(targets))
	}
	if targets[0].fingerprint != oldPin {
		t.Fatalf("poll target fingerprint = %q, want %q", targets[0].fingerprint, oldPin)
	}

	// The operator trusts a different certificate while the poll is in flight.
	trustedPin := "AA:BB:CC:DD"
	if _, err := db.Exec("UPDATE hosts SET cert_fingerprint = ?, pending_fingerprint = '', status = ? WHERE id = ?",
		trustedPin, statusOffline, id); err != nil {
		t.Fatalf("simulating trust: %v", err)
	}

	// The poll still verifies successfully: its TLS callback trusts the old
	// certificate it loaded at the start.
	app.pollHost(context.Background(), targets[0])

	var status, fingerprint, pending string
	var cpuUsage float64
	var cpuCores int
	if err := db.QueryRow("SELECT status, cert_fingerprint, pending_fingerprint, cpu_usage, cpu_cores FROM hosts WHERE id = ?", id).
		Scan(&status, &fingerprint, &pending, &cpuUsage, &cpuCores); err != nil {
		t.Fatalf("reading host after stale poll: %v", err)
	}
	if status != statusOffline {
		t.Errorf("status = %q, want untouched %q", status, statusOffline)
	}
	if fingerprint != trustedPin {
		t.Errorf("fingerprint = %q, want trusted pin %q", fingerprint, trustedPin)
	}
	if pending != "" {
		t.Errorf("pending fingerprint = %q, want untouched empty value", pending)
	}
	if cpuUsage != 42.5 || cpuCores != 0 {
		t.Errorf("stale poll wrote metrics: cpu=%v cores=%d", cpuUsage, cpuCores)
	}
	if got := countRows(t, db, "SELECT COUNT(*) FROM containers WHERE host_id = ?", id); got != 0 {
		t.Errorf("stale poll stored %d containers", got)
	}
}

func TestHostDeletedMidPollWritesNothing(t *testing.T) {
	app, db := newTestApp(t)
	id := insertHost(t, db, "Agent", "https://agent.example", "tok")
	if _, err := db.Exec("DELETE FROM hosts WHERE id = ?", id); err != nil {
		t.Fatalf("deleting host: %v", err)
	}

	metrics := sampleMetrics()
	if err := app.updateHostStatus(id, statusOnline, &metrics, "", "AA:BB:CC"); err != nil {
		t.Fatalf("updateHostStatus for a deleted host returned an error: %v", err)
	}
	if err := app.setHostStatus(id, statusOffline); err != nil {
		t.Fatalf("setHostStatus for a deleted host returned an error: %v", err)
	}
	if got := countRows(t, db, "SELECT COUNT(*) FROM containers WHERE host_id = ?", id); got != 0 {
		t.Errorf("deleted host left %d orphan container rows", got)
	}
	if got := countRows(t, db, "SELECT COUNT(*) FROM hosts WHERE id = ?", id); got != 0 {
		t.Errorf("deleted host reappeared: %d rows", got)
	}
}
