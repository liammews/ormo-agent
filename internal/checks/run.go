package checks

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Kinds of check.
const (
	KindHTTP = "http"
	KindTCP  = "tcp"
	KindPing = "ping"
)

// Error codes, as stored by Ormo (check_results.error_code).
const (
	ErrTimeout     = "timeout"
	ErrRefused     = "refused"
	ErrDNS         = "dns"
	ErrTLS         = "tls"
	ErrStatus      = "status"
	ErrKeyword     = "keyword"
	ErrBlocked     = "blocked"
	ErrUnreachable = "unreachable"
	ErrUnavailable = "unavailable"
	ErrOther       = "other"
)

// Limits shared with Ormo's validator.
const (
	MinTimeout        = time.Second
	MaxTimeout        = 30 * time.Second
	DefaultTimeout    = 10 * time.Second
	MaxBodyBytes      = 64 * 1024
	MaxRedirects      = 5
	MaxTargetLen      = 2048
	MaxKeywordLen     = 200
	MaxStatuses       = 10
	MaxErrorLen       = 160
	KeywordPresent    = "present"
	KeywordAbsent     = "absent"
	ExternalUserAgent = "OrmoBot/1.0 (+https://ormo.dev/bot)"
)

// Spec is one check as Ormo describes it to an agent or a probe.
type Spec struct {
	Kind    string
	Target  string
	Timeout time.Duration
	// Nil or empty: any 2xx.
	ExpectedStatuses []int
	Keyword          string
	// KeywordPresent (default) or KeywordAbsent.
	KeywordMode     string
	FollowRedirects bool
}

// SSLInfo is the certificate seen on the first verified handshake with the target's
// own host and port (not a redirect's).
type SSLInfo struct {
	NotAfter time.Time
	Issuer   string
	// Lower-case hex SHA-256 of the leaf certificate (DER).
	Fingerprint string
}

// Outcome is the result of one attempt.
type Outcome struct {
	OK         bool
	ResponseMs *int
	StatusCode *int
	// One of the Err* codes when not OK.
	ErrorCode string
	// Short and redacted: never a URL path or query, a keyword, a body or a raw error.
	Error string
	SSL   *SSLInfo
}

// Runner runs checks under a Policy.
type Runner struct {
	Policy    *Policy
	UserAgent string
	// Optional overrides, for tests.
	Lookup LookupFunc
	Exec   ExecFunc
	GOOS   string
	// Extra root CAs (tests); nil means the system pool.
	RootCAs *x509.CertPool
	// Optional: called before every connection, redirects included; an error stops it.
	BeforeDial func() error
}

func (r *Runner) policy() *Policy {
	if r.Policy == nil {
		return ExternalPolicy(nil)
	}
	return r.Policy
}

// Run performs one attempt of spec. It never panics on bad input: an invalid spec is
// an Outcome with ErrOther.
func (r *Runner) Run(ctx context.Context, spec Spec) Outcome {
	timeout := spec.Timeout
	if timeout < MinTimeout || timeout > MaxTimeout {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	switch spec.Kind {
	case KindHTTP:
		return r.runHTTP(ctx, spec)
	case KindTCP:
		return r.runTCP(ctx, spec)
	case KindPing:
		return r.runPing(ctx, spec, timeout)
	default:
		return fail(ErrOther, "Unsupported check type")
	}
}

func fail(code, msg string) Outcome {
	return Outcome{ErrorCode: code, Error: truncate(msg)}
}

func truncate(s string) string {
	if len(s) <= MaxErrorLen {
		return s
	}
	return s[:MaxErrorLen-3] + "..."
}

func ms(d time.Duration) *int {
	n := int(d.Milliseconds())
	return &n
}

// ParseHTTPTarget checks an http(s) target: scheme, host, no credentials, length.
func ParseHTTPTarget(raw string) (*url.URL, error) {
	if len(raw) > MaxTargetLen {
		return nil, errors.New("URL is too long")
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, errors.New("invalid URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, errors.New("only http and https URLs can be checked")
	}
	if u.Hostname() == "" {
		return nil, errors.New("URL has no host")
	}
	if u.User != nil {
		return nil, errors.New("URLs with credentials can't be checked")
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return nil, errors.New("invalid port")
		}
	}
	return u, nil
}

// ParseTCPTarget checks a host:port target.
func ParseTCPTarget(raw string) (string, string, error) {
	host, port, err := net.SplitHostPort(strings.TrimSpace(raw))
	if err != nil || host == "" || strings.ContainsAny(host, " \t\r\n/") {
		return "", "", errors.New("target must be host:port")
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", "", errors.New("invalid port")
	}
	return host, port, nil
}

// ParsePingTarget checks a bare host name or IP address.
func ParsePingTarget(raw string) (string, error) {
	host := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(raw), "["), "]")
	if host == "" || strings.HasPrefix(host, "-") || strings.ContainsAny(host, " \t\r\n/?#@") {
		return "", errors.New("invalid ping target")
	}
	return host, nil
}

func (r *Runner) runTCP(ctx context.Context, spec Spec) Outcome {
	host, port, err := ParseTCPTarget(spec.Target)
	if err != nil {
		return fail(ErrOther, "Invalid target: "+err.Error())
	}
	started := time.Now()
	conn, err := r.dial(ctx, "tcp", net.JoinHostPort(host, port))
	elapsed := time.Since(started)
	if err != nil {
		out := classify(err, ctx)
		out.ResponseMs = ms(elapsed)
		return out
	}
	_ = conn.Close()
	return Outcome{OK: true, ResponseMs: ms(elapsed)}
}

// classify turns a dial, TLS or HTTP error into a code and a fixed message. The raw
// error is never used: it can carry the URL, including its path and query.
func classify(err error, ctx context.Context) Outcome {
	var blocked *BlockedError
	if errors.As(err, &blocked) {
		return fail(ErrBlocked, blocked.Reason)
	}
	if errors.Is(err, context.DeadlineExceeded) || (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return fail(ErrTimeout, "Timed out")
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		if dnsErr.IsTimeout {
			return fail(ErrDNS, "DNS lookup timed out")
		}
		if dnsErr.IsNotFound {
			return fail(ErrDNS, "Host name not found")
		}
		return fail(ErrDNS, "DNS lookup failed")
	}
	if o, ok := classifyTLS(err); ok {
		return o
	}
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return fail(ErrRefused, "Connection refused")
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		return fail(ErrUnreachable, "Host unreachable")
	case errors.Is(err, syscall.ECONNRESET):
		return fail(ErrOther, "Connection reset")
	case errors.Is(err, errTooManyRedirects):
		return fail(ErrOther, fmt.Sprintf("More than %d redirects", MaxRedirects))
	case errors.Is(err, errBadRedirect):
		return fail(ErrOther, "Redirected to a URL that can't be checked")
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return fail(ErrTimeout, "Timed out")
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return fail(ErrUnreachable, "Couldn't connect")
	}
	return fail(ErrOther, "Request failed")
}

func classifyTLS(err error) (Outcome, bool) {
	var inv x509.CertificateInvalidError
	if errors.As(err, &inv) {
		if inv.Reason == x509.Expired {
			return fail(ErrTLS, "Certificate expired or not yet valid"), true
		}
		return fail(ErrTLS, "Certificate is invalid"), true
	}
	var host x509.HostnameError
	if errors.As(err, &host) {
		return fail(ErrTLS, "Certificate doesn't match the host name"), true
	}
	var unknown x509.UnknownAuthorityError
	if errors.As(err, &unknown) {
		return fail(ErrTLS, "Certificate isn't trusted"), true
	}
	var verify *tls.CertificateVerificationError
	if errors.As(err, &verify) {
		return fail(ErrTLS, "Certificate couldn't be verified"), true
	}
	var alert tls.AlertError
	var rec tls.RecordHeaderError
	if errors.As(err, &alert) || errors.As(err, &rec) || errors.Is(err, errTLSHandshake) {
		return fail(ErrTLS, "TLS handshake failed"), true
	}
	return Outcome{}, false
}

var errTLSHandshake = errors.New("tls handshake failed")

func sslInfo(cert *x509.Certificate) *SSLInfo {
	sum := sha256.Sum256(cert.Raw)
	issuer := cert.Issuer.CommonName
	if issuer == "" && len(cert.Issuer.Organization) > 0 {
		issuer = cert.Issuer.Organization[0]
	}
	if len(issuer) > 200 {
		issuer = issuer[:200]
	}
	return &SSLInfo{NotAfter: cert.NotAfter.UTC(), Issuer: issuer, Fingerprint: hex.EncodeToString(sum[:])}
}

// ExecFunc runs a command and returns its output; tests swap it.
type ExecFunc func(ctx context.Context, name string, args ...string) (stdout, stderr string, err error)

func defaultExec(ctx context.Context, name string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var out, errOut strings.Builder
	cmd.Stdout = &limitedWriter{w: &out, n: 16 * 1024}
	cmd.Stderr = &limitedWriter{w: &errOut, n: 16 * 1024}
	err := cmd.Run()
	return out.String(), errOut.String(), err
}

type limitedWriter struct {
	w *strings.Builder
	n int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.n > 0 {
		k := len(p)
		if k > l.n {
			k = l.n
		}
		l.w.Write(p[:k])
		l.n -= k
	}
	return len(p), nil
}
