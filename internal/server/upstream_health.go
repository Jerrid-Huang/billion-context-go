package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"math"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Upstream failure taxonomy and per-host health tracking, ported from
// src/upstream-fail.ts and src/upstream-alerts.ts.
//
// The alert table feeds /__bili/upstreams. The circuit breaker sits on the
// single egress funnel (postUpstreamPathQuery) so every lane benefits: after
// three consecutive final pre-response failures for a host, requests fail fast
// with 503 + Retry-After instead of burning a full cold send per round. One
// half-open probe is allowed per cooldown, and any resolved response closes
// the circuit and clears the host's alerts.

const (
	maxUpstreamAlerts    = 32
	upstreamAlertStale   = 5 * time.Minute
	circuitOpenAfter     = 3
	maxUpstreamCircuits  = 32
	defaultProbeCooldown = 60 * time.Second
)

var upstreamAlertKinds = map[string]bool{
	"connect-timeout":      true,
	"upstream-unreachable": true,
	"connect-refused":      true,
	"proxy-reset":          true,
	"upstream-reset":       true,
	"dns":                  true,
	"tls":                  true,
}

var upstreamFailureHints = map[string]string{
	"client-abort":             "downstream client disconnected \u2014 no bili-side action",
	"upstream-timeout":         "idle budget expired (headers/body) \u2014 check upstream health; not retried by design",
	"upstream-headers-timeout": "no first response byte within the explicitly-tightened first-byte budget \u2014 zero bytes were received",
	"connect-timeout":          "TCP handshake never completed \u2014 upstream/proxy unreachable or blackholed",
	"upstream-unreachable":     "ICMP no-route rejection (EHOSTUNREACH/ENETUNREACH/EHOSTDOWN) \u2014 nothing reached the upstream; check routing/firewall/ACL",
	"proxy-reset":              "proxy dropped the connection before the response \u2014 check proxy idle-recycle/payload limits",
	"upstream-reset":           "upstream/network reset before the response \u2014 check upstream and local network",
	"connect-refused":          "TCP refused (proxy when configured, else upstream) \u2014 endpoint down or wrong port",
	"dns":                      "name resolution failed \u2014 DNS server or hostname typo",
	"tls":                      "TLS/certificate failure at CONNECT or upstream handshake \u2014 CA/proxy MITM config",
	"unknown":                  "unclassified transport failure \u2014 full masked error chain is on this log line",
}

type upstreamAlert struct {
	kind      string
	host      string
	code      string
	hint      string
	firstSeen time.Time
	lastSeen  time.Time
	count     int
}

type upstreamCircuitFailure struct {
	kind   string
	detail string
	code   string
	at     time.Time
}

type upstreamCircuitState struct {
	host                string
	consecutiveFailures int
	openedAt            *time.Time
	nextProbeAt         *time.Time
	lastFailure         *upstreamCircuitFailure
}

type upstreamCircuitEntry struct {
	state         upstreamCircuitState
	probeInFlight bool
	probeAt       time.Time
}

type upstreamHealth struct {
	mu            sync.Mutex
	alerts        map[string]*upstreamAlert
	circuits      map[string]*upstreamCircuitEntry
	probeCooldown time.Duration
	now           func() time.Time
	logf          func(format string, args ...any)
}

func newUpstreamHealth(logf func(format string, args ...any)) *upstreamHealth {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &upstreamHealth{
		alerts:        map[string]*upstreamAlert{},
		circuits:      map[string]*upstreamCircuitEntry{},
		probeCooldown: defaultProbeCooldown,
		now:           time.Now,
		logf:          logf,
	}
}

// upstreamCircuitOpenError is returned by postUpstreamPathQuery while a host's
// circuit is open. writeUpstreamFailure renders it as 503 + Retry-After.
type upstreamCircuitOpenError struct {
	reason     string
	retryAfter time.Duration
}

func (e *upstreamCircuitOpenError) Error() string { return "acp-proxy failure: " + e.reason }

func (s *Server) writeUpstreamFailure(w http.ResponseWriter, err error) {
	var open *upstreamCircuitOpenError
	if errors.As(err, &open) {
		seconds := int(math.Ceil(open.retryAfter.Seconds()))
		if seconds < 1 {
			seconds = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		writeError(w, http.StatusServiceUnavailable, "api_error", open.Error())
		return
	}
	writeError(w, http.StatusBadGateway, "api_error", "upstream request failed")
}

func (h *upstreamHealth) probeCooldownForTest(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.probeCooldown = d
}

func (h *upstreamHealth) setNowForTest(now func() time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.now = now
}

func (h *upstreamHealth) clearHostLocked(host string) {
	for key, a := range h.alerts {
		if a.host == host {
			delete(h.alerts, key)
		}
	}
	delete(h.circuits, host)
}

func (h *upstreamHealth) recordFailure(host string, err error, detail string) {
	kind, code := classifyUpstreamFailure(err)
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()

	if upstreamAlertKinds[kind] {
		h.recordAlertLocked(kind, host, code, now)
	}

	entry := h.circuits[host]
	if entry == nil {
		if !upstreamAlertKinds[kind] {
			return
		}
		if len(h.circuits) >= maxUpstreamCircuits {
			var oldestKey string
			var oldestAt time.Time
			first := true
			for key, candidate := range h.circuits {
				t := candidate.state.openedAt
				if candidate.state.lastFailure != nil {
					t = &candidate.state.lastFailure.at
				}
				if first || t.After(oldestAt) {
					first = false
					oldestKey = key
					oldestAt = *t
				}
			}
			if oldestKey != "" {
				delete(h.circuits, oldestKey)
			}
		}
		entry = &upstreamCircuitEntry{state: upstreamCircuitState{host: host}}
		h.circuits[host] = entry
	}

	shortDetail := truncateAtBoundary(detail, 240)
	if entry.state.openedAt != nil {
		// Open: the half-open probe finished without a response. Release the
		// slot and re-arm the cooldown regardless of kind.
		entry.state.lastFailure = &upstreamCircuitFailure{kind: kind, detail: shortDetail, code: code, at: now}
		entry.probeInFlight = false
		next := now.Add(h.probeCooldown)
		entry.state.nextProbeAt = &next
		h.logf("[server] upstream circuit probe FAILED for %s (%s) \u2014 re-armed until %s", host, kind, next.Format(time.RFC3339))
		return
	}

	if !upstreamAlertKinds[kind] {
		return
	}
	entry.state.lastFailure = &upstreamCircuitFailure{kind: kind, detail: shortDetail, code: code, at: now}
	entry.state.consecutiveFailures++
	if entry.state.consecutiveFailures >= circuitOpenAfter {
		next := now.Add(h.probeCooldown)
		entry.state.openedAt = &now
		entry.state.nextProbeAt = &next
		h.logf("[server] upstream circuit OPEN for %s after %d consecutive pre-response failures (last: %s) \u2014 requests fail fast until a probe succeeds (next probe %s)", host, entry.state.consecutiveFailures, kind, next.Format(time.RFC3339))
	}
}

func (h *upstreamHealth) recordAlertLocked(kind, host, code string, now time.Time) {
	key := kind + "\x00" + host
	if existing := h.alerts[key]; existing != nil {
		existing.lastSeen = now
		existing.count++
		existing.hint = upstreamFailureHints[kind]
		if code != "" {
			existing.code = code
		}
		return
	}
	if len(h.alerts) >= maxUpstreamAlerts {
		var oldestKey string
		var oldestAt time.Time
		first := true
		for candidateKey, candidate := range h.alerts {
			if first || candidate.lastSeen.Before(oldestAt) {
				first = false
				oldestKey = candidateKey
				oldestAt = candidate.lastSeen
			}
		}
		if oldestKey != "" {
			delete(h.alerts, oldestKey)
		}
	}
	h.alerts[key] = &upstreamAlert{kind: kind, host: host, code: code, hint: upstreamFailureHints[kind], firstSeen: now, lastSeen: now, count: 1}
}

// recordSuccess is called for any resolved response, even an HTTP error: the
// path works, so alerts drain and the circuit closes.
func (h *upstreamHealth) recordSuccess(host string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if entry := h.circuits[host]; entry != nil && entry.state.openedAt != nil {
		h.logf("[server] upstream circuit CLOSED for %s \u2014 a response arrived from the endpoint", host)
	}
	h.clearHostLocked(host)
}

// blockReason consults the circuit before a send. A nil error means the request
// may proceed (possibly as the single half-open probe).
func (h *upstreamHealth) blockReason(host string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	entry := h.circuits[host]
	if entry == nil || entry.state.openedAt == nil {
		return nil
	}
	next := now
	if entry.state.nextProbeAt != nil {
		next = *entry.state.nextProbeAt
	}
	retryAfter := next.Sub(now)
	if retryAfter < 0 {
		retryAfter = 0
	}
	if now.Before(next) {
		return &upstreamCircuitOpenError{reason: entry.blockReasonText(now), retryAfter: retryAfter}
	}
	if entry.probeInFlight && now.Sub(entry.probeAt) < h.probeCooldown {
		return &upstreamCircuitOpenError{reason: entry.blockReasonText(now), retryAfter: retryAfter}
	}
	entry.probeInFlight = true
	entry.probeAt = now
	return nil
}

func (e *upstreamCircuitEntry) blockReasonText(now time.Time) string {
	state := e.state
	last := ""
	if state.lastFailure != nil {
		last = " \u00b7 last failure " + state.lastFailure.kind
		if state.lastFailure.detail != "" {
			last += " (" + state.lastFailure.detail + ")"
		}
		last += " @ " + state.lastFailure.at.UTC().Format(time.RFC3339)
	}
	wait := 0
	if state.nextProbeAt != nil {
		wait = int(math.Max(0, math.Ceil(state.nextProbeAt.Sub(now).Seconds())))
	}
	return "upstream circuit open for " + state.host + last + " \u2014 next probe in " + strconv.Itoa(wait) + "s"
}

type upstreamHealthCircuitReport struct {
	State         string `json:"state"`
	NextProbeInMs int64  `json:"nextProbeInMs"`
}

type upstreamHealthEntry struct {
	Host      string                       `json:"host"`
	Port      *int                         `json:"port"`
	Kind      string                       `json:"kind"`
	Code      string                       `json:"code,omitempty"`
	Hint      string                       `json:"hint,omitempty"`
	Count     int                          `json:"count"`
	FirstSeen int64                        `json:"firstSeen"`
	LastSeen  int64                        `json:"lastSeen"`
	Circuit   *upstreamHealthCircuitReport `json:"circuit"`
}

type upstreamHealthReport struct {
	Upstreams []upstreamHealthEntry `json:"upstreams"`
}

func (h *upstreamHealth) report() upstreamHealthReport {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()

	for key, a := range h.alerts {
		if now.Sub(a.lastSeen) > upstreamAlertStale {
			delete(h.alerts, key)
		}
	}

	type hostAcc struct {
		alerts  []*upstreamAlert
		circuit *upstreamCircuitState
	}
	byHost := map[string]*hostAcc{}
	touch := func(host string) *hostAcc {
		acc := byHost[host]
		if acc == nil {
			acc = &hostAcc{}
			byHost[host] = acc
		}
		return acc
	}
	for _, a := range h.alerts {
		acc := touch(a.host)
		acc.alerts = append(acc.alerts, a)
	}
	for _, e := range h.circuits {
		if e.state.openedAt != nil && !e.isOpenStale(now) {
			touch(e.state.host).circuit = &e.state
		}
	}

	entries := make([]upstreamHealthEntry, 0, len(byHost))
	for host, acc := range byHost {
		var latest *upstreamAlert
		for _, a := range acc.alerts {
			if latest == nil || a.lastSeen.After(latest.lastSeen) {
				latest = a
			}
		}
		kind := "unknown"
		code := ""
		hint := ""
		if acc.circuit != nil && acc.circuit.lastFailure != nil {
			kind = acc.circuit.lastFailure.kind
			code = acc.circuit.lastFailure.code
			hint = acc.circuit.lastFailure.detail
		}
		if latest != nil {
			if acc.circuit == nil || acc.circuit.lastFailure == nil {
				kind = latest.kind
			}
			if code == "" {
				code = latest.code
			}
			hint = latest.hint
		}
		count := 0
		firstSeen := time.Time{}
		lastSeen := time.Time{}
		for _, a := range acc.alerts {
			count += a.count
			if firstSeen.IsZero() || a.firstSeen.Before(firstSeen) {
				firstSeen = a.firstSeen
			}
			if lastSeen.IsZero() || a.lastSeen.After(lastSeen) {
				lastSeen = a.lastSeen
			}
		}
		if acc.circuit != nil {
			count = acc.circuit.consecutiveFailures
			opened := now
			if acc.circuit.openedAt != nil {
				opened = *acc.circuit.openedAt
			}
			if firstSeen.IsZero() || opened.Before(firstSeen) {
				firstSeen = opened
			}
			end := now
			if acc.circuit.lastFailure != nil {
				end = acc.circuit.lastFailure.at
			}
			if lastSeen.IsZero() || end.After(lastSeen) {
				lastSeen = end
			}
		}

		var port *int
		if _, portString, err := net.SplitHostPort(host); err == nil {
			if p, err := strconv.Atoi(portString); err == nil && p > 0 && p <= 65535 {
				port = &p
			}
		}

		entry := upstreamHealthEntry{
			Host:      host,
			Port:      port,
			Kind:      kind,
			Code:      code,
			Hint:      hint,
			Count:     count,
			FirstSeen: firstSeen.UnixMilli(),
			LastSeen:  lastSeen.UnixMilli(),
		}
		if acc.circuit != nil {
			remaining := int64(0)
			if acc.circuit.nextProbeAt != nil {
				remaining = acc.circuit.nextProbeAt.Sub(now).Milliseconds()
				if remaining < 0 {
					remaining = 0
				}
			}
			entry.Circuit = &upstreamHealthCircuitReport{State: "open", NextProbeInMs: remaining}
		}
		entries = append(entries, entry)
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].LastSeen > entries[j].LastSeen })
	return upstreamHealthReport{Upstreams: entries}
}

func (e *upstreamCircuitEntry) isOpenStale(now time.Time) bool {
	if e.state.openedAt == nil {
		return false
	}
	anchor := now
	if e.state.nextProbeAt != nil {
		anchor = *e.state.nextProbeAt
	} else if e.state.lastFailure != nil {
		anchor = e.state.lastFailure.at
	} else {
		anchor = *e.state.openedAt
	}
	return now.Sub(anchor) > upstreamAlertStale
}

func (s *Server) serveUpstreams(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		w.Header().Set("Access-Control-Allow-Origin", origin)
	}
	if s.upstreamHealth == nil {
		writeJSON(w, http.StatusOK, upstreamHealthReport{Upstreams: []upstreamHealthEntry{}})
		return
	}
	writeJSON(w, http.StatusOK, s.upstreamHealth.report())
}

func truncateAtBoundary(s string, max int) string {
	if s == "" || len(s) <= max {
		return s
	}
	head := s[:max]
	if idx := strings.LastIndexByte(head, ' '); idx > 0 {
		return head[:idx] + "\u2026"
	}
	return head + "\u2026"
}

func classifyUpstreamFailure(err error) (kind, code string) {
	if err == nil {
		return "unknown", ""
	}
	if errors.Is(err, context.Canceled) {
		return "client-abort", ""
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		if dnsErr.IsTimeout || dnsErr.IsTemporary {
			return "dns", "EAI_AGAIN"
		}
		return "dns", "ENOTFOUND"
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" && opErr.Timeout() {
		return "connect-timeout", "ETIMEDOUT"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "upstream-timeout", "ETIMEDOUT"
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch errno {
		case syscall.ECONNREFUSED:
			return "connect-refused", "ECONNREFUSED"
		case syscall.ECONNRESET, syscall.EPIPE, syscall.ECONNABORTED:
			return "upstream-reset", errnoCode(errno)
		case syscall.EHOSTUNREACH, syscall.ENETUNREACH, syscall.EHOSTDOWN:
			return "upstream-unreachable", errnoCode(errno)
		case syscall.ETIMEDOUT:
			return "upstream-timeout", "ETIMEDOUT"
		}
	}
	var unknownAuthority x509.UnknownAuthorityError
	var hostnameErr x509.HostnameError
	var certInvalid x509.CertificateInvalidError
	var recordHeader tls.RecordHeaderError
	if errors.As(err, &unknownAuthority) || errors.As(err, &hostnameErr) || errors.As(err, &certInvalid) || errors.As(err, &recordHeader) {
		return "tls", "CERT"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "upstream-timeout", "ETIMEDOUT"
	}
	text := strings.ToLower(err.Error())
	if strings.Contains(text, "tls:") || strings.Contains(text, "x509:") || strings.Contains(text, "certificate") {
		return "tls", "CERT"
	}
	return "unknown", ""
}

func errnoCode(errno syscall.Errno) string {
	switch errno {
	case syscall.ECONNREFUSED:
		return "ECONNREFUSED"
	case syscall.ECONNRESET:
		return "ECONNRESET"
	case syscall.EPIPE:
		return "EPIPE"
	case syscall.ECONNABORTED:
		return "ECONNABORTED"
	case syscall.EHOSTUNREACH:
		return "EHOSTUNREACH"
	case syscall.ENETUNREACH:
		return "ENETUNREACH"
	case syscall.EHOSTDOWN:
		return "EHOSTDOWN"
	case syscall.ETIMEDOUT:
		return "ETIMEDOUT"
	}
	return ""
}
