package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxCheckBodyBytes     = 64 * 1024
	maxPendingCheckResult = 100
	maxCheckRedirects     = 5
)

type runningCheck struct {
	spec   AssignedCheck
	cancel context.CancelFunc
}

type CheckRunner struct {
	mu      sync.Mutex
	active  map[string]runningCheck
	pending []CheckResult
	wg      sync.WaitGroup
}

func NewCheckRunner() *CheckRunner {
	return &CheckRunner{
		active: make(map[string]runningCheck),
	}
}

func (r *CheckRunner) Sync(parent context.Context, assigned []AssignedCheck) {
	r.mu.Lock()
	defer r.mu.Unlock()

	desired := make(map[string]AssignedCheck, len(assigned))
	for _, c := range assigned {
		if c.ID != "" {
			desired[c.ID] = c
		}
	}

	for id, cur := range r.active {
		next, keep := desired[id]
		if !keep || !equalAssignedCheck(cur.spec, next) {
			cur.cancel()
			delete(r.active, id)
		}
	}

	for id, spec := range desired {
		if _, exists := r.active[id]; exists {
			continue
		}
		ctx, cancel := context.WithCancel(parent)
		r.active[id] = runningCheck{spec: spec, cancel: cancel}
		r.wg.Add(1)
		go func(c AssignedCheck) {
			defer r.wg.Done()
			r.loopCheck(ctx, c)
		}(spec)
	}
}

func (r *CheckRunner) Stop() {
	r.mu.Lock()
	for id, cur := range r.active {
		cur.cancel()
		delete(r.active, id)
	}
	r.mu.Unlock()
	r.wg.Wait()
}

func (r *CheckRunner) Take(limit int) []CheckResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.pending) == 0 {
		return nil
	}
	n := len(r.pending)
	if limit > 0 && n > limit {
		n = limit
	}
	out := make([]CheckResult, n)
	copy(out, r.pending[:n])
	r.pending = r.pending[n:]
	return out
}

func (r *CheckRunner) Retry(results []CheckResult) {
	if len(results) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	combined := make([]CheckResult, 0, len(results)+len(r.pending))
	combined = append(combined, results...)
	combined = append(combined, r.pending...)
	if len(combined) > maxPendingCheckResult {
		combined = combined[len(combined)-maxPendingCheckResult:]
	}
	r.pending = combined
}

func (r *CheckRunner) pushResult(res CheckResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pending = append(r.pending, res)
	if len(r.pending) > maxPendingCheckResult {
		r.pending = r.pending[len(r.pending)-maxPendingCheckResult:]
	}
}

func (r *CheckRunner) loopCheck(ctx context.Context, spec AssignedCheck) {
	interval := time.Duration(spec.IntervalSec) * time.Second
	if interval < 10*time.Second {
		interval = 30 * time.Second
	}

	run := func() {
		res := executeAgentCheck(ctx, spec)
		if ctx.Err() != nil {
			return
		}
		r.pushResult(res)
	}

	run()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}

func equalAssignedCheck(a, b AssignedCheck) bool {
	if a.ID != b.ID || a.Kind != b.Kind || a.Target != b.Target ||
		a.IntervalSec != b.IntervalSec || a.TimeoutMs != b.TimeoutMs ||
		a.Keyword != b.Keyword || a.SSLWarnDays != b.SSLWarnDays {
		return false
	}
	if (a.ExpectedStatus == nil) != (b.ExpectedStatus == nil) {
		return false
	}
	if a.ExpectedStatus != nil && *a.ExpectedStatus != *b.ExpectedStatus {
		return false
	}
	return true
}

func executeAgentCheck(ctx context.Context, spec AssignedCheck) CheckResult {
	timeout := time.Duration(spec.TimeoutMs) * time.Millisecond
	if timeout < time.Second || timeout > 30*time.Second {
		timeout = 10 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	nowIso := time.Now().UTC().Format(time.RFC3339Nano)
	res := CheckResult{
		CheckID:   spec.ID,
		CheckedAt: nowIso,
	}

	switch spec.Kind {
	case "http":
		runAgentHTTPCheck(runCtx, spec, timeout, &res)
	case "tcp":
		runAgentTCPCheck(runCtx, spec, timeout, &res)
	case "ssl":
		runAgentSSLCheck(runCtx, spec, timeout, &res)
	case "ping":
		runAgentPingCheck(runCtx, spec, timeout, &res)
	default:
		res.Error = "Unsupported check type"
	}
	return res
}

func runAgentHTTPCheck(ctx context.Context, spec AssignedCheck, timeout time.Duration, res *CheckResult) {
	u, err := url.Parse(strings.TrimSpace(spec.Target))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		res.Error = "Invalid URL"
		return
	}

	client := &http.Client{
		Timeout: timeout,
		CheckRedirect: func(_ *http.Request, via []*http.Request) error {
			if len(via) > maxCheckRedirects {
				return errors.New("too many redirects")
			}
			return nil
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		res.Error = "Invalid request"
		return
	}
	req.Header.Set("User-Agent", "ormo-agent/"+AgentVersion)

	started := time.Now()
	resp, err := client.Do(req)
	elapsed := int(time.Since(started).Milliseconds())
	res.ResponseMs = &elapsed
	if err != nil {
		res.Error = sanitizeAgentError(err, "Request failed")
		return
	}
	defer resp.Body.Close()

	code := resp.StatusCode
	res.StatusCode = &code

	if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		exp := resp.TLS.PeerCertificates[0].NotAfter.UTC().Format(time.RFC3339)
		res.SSLExpiresAt = &exp
	}

	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxCheckBodyBytes))

	expected := 200
	if spec.ExpectedStatus != nil {
		expected = *spec.ExpectedStatus
		if code != expected {
			res.Error = fmt.Sprintf("HTTP %d (expected %d)", code, expected)
			return
		}
	} else if code < 200 || code >= 300 {
		res.Error = fmt.Sprintf("HTTP %d", code)
		return
	}

	kw := strings.TrimSpace(spec.Keyword)
	if kw != "" && !bytes.Contains(body, []byte(kw)) {
		res.Error = "Expected keyword not found"
		return
	}

	res.OK = true
}

func parseAgentHostPort(raw string, defaultPort int) (string, int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", 0, errors.New("target is required")
	}
	if strings.HasPrefix(strings.ToLower(trimmed), "http://") || strings.HasPrefix(strings.ToLower(trimmed), "https://") {
		u, err := url.Parse(trimmed)
		if err != nil || u.Hostname() == "" {
			return "", 0, errors.New("invalid URL")
		}
		if p := u.Port(); p != "" {
			n, err := strconv.Atoi(p)
			if err != nil || n < 1 || n > 65535 {
				return "", 0, errors.New("invalid port")
			}
			return u.Hostname(), n, nil
		}
		if strings.EqualFold(u.Scheme, "https") {
			return u.Hostname(), 443, nil
		}
		return u.Hostname(), 80, nil
	}

	host, portStr, err := net.SplitHostPort(trimmed)
	if err == nil {
		n, err := strconv.Atoi(portStr)
		if err != nil || n < 1 || n > 65535 || strings.TrimSpace(host) == "" {
			return "", 0, errors.New("invalid host:port")
		}
		return host, n, nil
	}

	if defaultPort > 0 && !strings.ContainsAny(trimmed, " \t\r\n") {
		return strings.Trim(trimmed, "[]"), defaultPort, nil
	}
	return "", 0, errors.New("port is required (e.g. 127.0.0.1:11434)")
}

func runAgentTCPCheck(ctx context.Context, spec AssignedCheck, timeout time.Duration, res *CheckResult) {
	host, port, err := parseAgentHostPort(spec.Target, 0)
	if err != nil {
		res.Error = sanitizeAgentError(err, "Invalid TCP target")
		return
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	dialer := &net.Dialer{Timeout: timeout}
	started := time.Now()
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	elapsed := int(time.Since(started).Milliseconds())
	res.ResponseMs = &elapsed
	if err != nil {
		res.Error = sanitizeAgentError(err, fmt.Sprintf("Connection failed on port %d", port))
		return
	}
	_ = conn.Close()
	res.OK = true
}

func runAgentSSLCheck(ctx context.Context, spec AssignedCheck, timeout time.Duration, res *CheckResult) {
	host, port, err := parseAgentHostPort(spec.Target, 443)
	if err != nil {
		res.Error = sanitizeAgentError(err, "Invalid SSL target")
		return
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: timeout},
		Config:    &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12},
	}
	started := time.Now()
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	elapsed := int(time.Since(started).Milliseconds())
	res.ResponseMs = &elapsed
	if err != nil {
		res.Error = sanitizeAgentError(err, "TLS handshake failed")
		return
	}
	defer conn.Close()

	tlsConn, ok := conn.(*tls.Conn)
	if !ok || len(tlsConn.ConnectionState().PeerCertificates) == 0 {
		res.Error = "No TLS certificate presented"
		return
	}
	leaf := tlsConn.ConnectionState().PeerCertificates[0]
	exp := leaf.NotAfter.UTC().Format(time.RFC3339)
	res.SSLExpiresAt = &exp
	if time.Now().After(leaf.NotAfter) {
		res.Error = "SSL certificate expired"
		return
	}
	res.OK = true
}

var pingTimeRe = regexp.MustCompile(`(?i)time[=<]\s*([0-9.]+)\s*ms`)

func validatePingHost(raw string) (string, error) {
	host := strings.TrimSpace(raw)
	if host == "" || strings.HasPrefix(host, "-") || strings.Contains(host, "://") || strings.ContainsAny(host, " \t\r\n/") {
		return "", errors.New("invalid ping target")
	}
	return host, nil
}

func buildAgentPingArgs(goos, host string, timeoutSec int) []string {
	if timeoutSec < 1 {
		timeoutSec = 1
	}
	if timeoutSec > 30 {
		timeoutSec = 30
	}
	if goos == "darwin" {
		// macOS ping -W expects milliseconds.
		return []string{"-c", "1", "-W", strconv.Itoa(timeoutSec * 1000), host}
	}
	return []string{"-c", "1", "-W", strconv.Itoa(timeoutSec), "--", host}
}

func parsePingDurationMs(stdout string, fallback int) int {
	m := pingTimeRe.FindStringSubmatch(stdout)
	if len(m) == 2 {
		if f, err := strconv.ParseFloat(m[1], 64); err == nil && !math.IsNaN(f) && f >= 0 {
			return int(math.Round(f))
		}
	}
	return fallback
}

func classifyPingError(err error, stderr string) string {
	lower := strings.ToLower(stderr)
	if strings.Contains(lower, "operation not permitted") || strings.Contains(lower, "permission denied") || strings.Contains(lower, "socket:") {
		return "Ping unavailable (missing permissions)"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "Ping timed out"
	}
	return "Host unreachable"
}

func runAgentPingCheck(ctx context.Context, spec AssignedCheck, timeout time.Duration, res *CheckResult) {
	host, err := validatePingHost(spec.Target)
	if err != nil {
		res.Error = "Invalid ping target"
		return
	}
	timeoutSec := int(math.Ceil(timeout.Seconds()))
	args := buildAgentPingArgs(runtime.GOOS, host, timeoutSec)
	cmd := exec.CommandContext(ctx, "ping", args...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf

	started := time.Now()
	err = cmd.Run()
	elapsed := int(time.Since(started).Milliseconds())
	if err != nil {
		res.Error = classifyPingError(ctx.Err(), errBuf.String())
		return
	}
	ms := parsePingDurationMs(outBuf.String(), elapsed)
	res.ResponseMs = &ms
	res.OK = true
}

func sanitizeAgentError(err error, fallback string) string {
	if err == nil {
		return fallback
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "Request timed out"
	}
	msg := err.Error()
	if strings.Contains(strings.ToLower(msg), "connection refused") {
		return "Connection refused"
	}
	if strings.Contains(strings.ToLower(msg), "certificate has expired") {
		return "SSL certificate expired"
	}
	if strings.Contains(strings.ToLower(msg), "timeout") {
		return "Request timed out"
	}
	cleaned := strings.Join(strings.Fields(msg), " ")
	if cleaned == "" {
		return fallback
	}
	if len(cleaned) > 160 {
		return cleaned[:157] + "..."
	}
	return cleaned
}
