package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	pollInterval = 15 * time.Second
	// Agents may spend up to ~10s sampling every container before responding.
	pollTimeout        = 20 * time.Second
	trustPollTimeout   = 5 * time.Second
	maxPollConcurrency = 10
	maxResponseBytes   = 10 << 20
)

// errCertMismatch is returned from the TLS callback when the agent presents a
// certificate that differs from the pinned fingerprint.
var errCertMismatch = errors.New("agent certificate fingerprint mismatch")

type pollTarget struct {
	id          int
	url         string
	token       string
	fingerprint string
}

// startPoller polls all hosts, then waits for the next tick. A ticker (rather
// than sleeping inside a loop) keeps polls from overlapping: ticks that arrive
// while a poll is running are dropped.
func (a *App) startPoller(ctx context.Context) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		a.pollAllHosts(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (a *App) pollAllHosts(ctx context.Context) {
	targets, err := a.loadPollTargets()
	if err != nil {
		slog.Error("loading hosts for polling failed", "error", err)
		return
	}

	sem := make(chan struct{}, maxPollConcurrency)
	var wg sync.WaitGroup
	for _, target := range targets {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Add(1)
		go func(t pollTarget) {
			defer wg.Done()
			defer func() { <-sem }()
			a.pollHost(ctx, t)
		}(target)
	}
	wg.Wait()
}

// loadPollTargets reads every host into memory before any network calls so no
// database cursor is held open while polling.
func (a *App) loadPollTargets() ([]pollTarget, error) {
	rows, err := a.DB.Query("SELECT id, url, token, cert_fingerprint FROM hosts")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	targets := make([]pollTarget, 0)
	for rows.Next() {
		var t pollTarget
		if err := rows.Scan(&t.id, &t.url, &t.token, &t.fingerprint); err != nil {
			return nil, err
		}
		targets = append(targets, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return targets, nil
}

func (a *App) pollHostByID(ctx context.Context, id int) {
	var t pollTarget
	err := a.DB.QueryRow("SELECT id, url, token, cert_fingerprint FROM hosts WHERE id = ?", id).
		Scan(&t.id, &t.url, &t.token, &t.fingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return
	}
	if err != nil {
		slog.Error("loading host for immediate poll failed", "host_id", id, "error", err)
		return
	}
	a.pollHost(ctx, t)
}

func (a *App) pollHost(ctx context.Context, target pollTarget) {
	var observed atomic.Value

	transport := &http.Transport{
		Proxy:             http.ProxyFromEnvironment,
		DisableKeepAlives: true,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			// Agents use self-signed certificates, so normal CA verification is
			// impossible. Trust is established by pinning the leaf certificate's
			// SHA-256 fingerprint in VerifyConnection instead.
			InsecureSkipVerify: true,
			VerifyConnection: func(cs tls.ConnectionState) error {
				if len(cs.PeerCertificates) == 0 {
					return errors.New("agent presented no certificate")
				}
				fingerprint := certificateFingerprint(cs.PeerCertificates[0].Raw)
				observed.Store(fingerprint)
				if target.fingerprint != "" && !strings.EqualFold(fingerprint, target.fingerprint) {
					return errCertMismatch
				}
				return nil
			},
		},
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   pollTimeout,
		// Never follow redirects: an agent that answers with a 3xx is not
		// serving metrics, and following one would move the request (and the
		// bearer token) to a different origin.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	defer transport.CloseIdleConnections()

	// Refuse anything but https. Legacy rows may predate the validation added
	// by the add-host handler.
	parsedURL, err := url.Parse(target.url)
	if err != nil || !strings.EqualFold(parsedURL.Scheme, "https") {
		a.failPoll(target.id, statusOffline, "host url is not https",
			fmt.Errorf("url %q must use https", target.url))
		return
	}

	// Hosts created by older versions may still carry a trailing slash.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(target.url, "/")+"/metrics", nil)
	if err != nil {
		a.failPoll(target.id, statusOffline, "building agent request", err)
		return
	}
	if target.token != "" {
		req.Header.Set("Authorization", "Bearer "+target.token)
	}

	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, errCertMismatch) {
			observedFP, _ := observed.Load().(string)
			if err := a.recordCertMismatch(target.id, target.fingerprint, observedFP); err != nil {
				slog.Error("recording certificate mismatch failed", "host_id", target.id, "error", err)
			}
			return
		}
		if ctx.Err() != nil {
			// The poll was cancelled, not failed: the server is shutting
			// down, or a caller's deadline ran out (the trust handler then
			// polls again in the background). Either way, not a host failure.
			return
		}
		a.failPoll(target.id, statusOffline, "agent request failed", err)
		return
	}
	defer resp.Body.Close()

	// A successful TLS handshake must have produced a fingerprint. Without one
	// we cannot make a trust decision, so the response is not accepted.
	observedFingerprint, _ := observed.Load().(string)
	if observedFingerprint == "" {
		a.failPoll(target.id, statusOffline, "agent presented no certificate fingerprint",
			errors.New("empty observed fingerprint"))
		return
	}

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		a.failPoll(target.id, statusOffline, "agent returned a redirect",
			fmt.Errorf("status %d from %s", resp.StatusCode, resp.Header.Get("Location")))
		return
	}

	if resp.StatusCode == http.StatusUnauthorized {
		slog.Warn("agent rejected the configured token", "host_id", target.id)
		a.recordFailure(target.id, statusUnauthorized)
		return
	}
	if resp.StatusCode != http.StatusOK {
		a.failPoll(target.id, statusOffline, "unexpected agent status",
			fmt.Errorf("status %d", resp.StatusCode))
		return
	}

	var metrics AgentMetricsResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&metrics); err != nil {
		a.failPoll(target.id, statusOffline, "decoding agent metrics", err)
		return
	}

	if err := a.updateHostStatus(target.id, statusOnline, &metrics, target.fingerprint, observedFingerprint); err != nil {
		slog.Error("updating host metrics failed", "host_id", target.id, "error", err)
	}
}

func (a *App) recordFailure(id int, status string) {
	if err := a.setHostStatus(id, status); err != nil {
		slog.Error("updating host status failed", "host_id", id, "status", status, "error", err)
	}
}

func (a *App) failPoll(id int, status, msg string, err error) {
	slog.Warn(msg, "host_id", id, "error", err)
	a.recordFailure(id, status)
}

func (a *App) pollAsync(id int) {
	if a.DisableBackgroundPoll {
		return
	}
	ctx := a.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	a.pollWG.Add(1)
	go func() {
		defer a.pollWG.Done()
		a.pollHostByID(ctx, id)
	}()
}

// certificateFingerprint formats a SHA-256 digest as uppercase colon-separated
// hex, e.g. AB:CD:EF:...
func certificateFingerprint(raw []byte) string {
	sum := sha256.Sum256(raw)
	encoded := strings.ToUpper(hex.EncodeToString(sum[:]))
	var b strings.Builder
	b.Grow(len(encoded) + len(encoded)/2 - 1)
	for i := 0; i < len(encoded); i += 2 {
		if i > 0 {
			b.WriteByte(':')
		}
		b.WriteString(encoded[i : i+2])
	}
	return b.String()
}
