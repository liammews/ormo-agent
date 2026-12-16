package checks

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	errTooManyRedirects = errors.New("too many redirects")
	errBadRedirect      = errors.New("redirect to an unsupported URL")
)

func (r *Runner) runHTTP(ctx context.Context, spec Spec) Outcome {
	target, err := ParseHTTPTarget(spec.Target)
	if err != nil {
		return fail(ErrOther, "Invalid target: "+err.Error())
	}
	// Keep-alives are off, so the first connection is the target's own origin; later
	// ones are redirects. Only that first one's certificate is reported.
	var (
		sslMu  sync.Mutex
		ssl    *SSLInfo
		dialed atomic.Int32
	)
	transport := &http.Transport{
		// Never an environment proxy: the guard must see the real destination.
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialed.Add(1)
			return r.dial(ctx, network, addr)
		},
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			first := dialed.Add(1) == 1
			raw, err := r.dial(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			host, _, _ := net.SplitHostPort(addr)
			conn := tls.Client(raw, &tls.Config{
				ServerName: strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"),
				MinVersion: tls.VersionTLS12,
				NextProtos: []string{"http/1.1"},
				RootCAs:    r.RootCAs,
			})
			if err := conn.HandshakeContext(ctx); err != nil {
				_ = raw.Close()
				if _, ok := classifyTLS(err); ok || errors.Is(err, context.DeadlineExceeded) {
					return nil, err
				}
				return nil, fmt.Errorf("%w: %w", errTLSHandshake, err)
			}
			if first {
				state := conn.ConnectionState()
				sslMu.Lock()
				if ssl == nil && len(state.PeerCertificates) > 0 {
					ssl = sslInfo(state.PeerCertificates[0])
				}
				sslMu.Unlock()
			}
			return conn, nil
		},
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: MaxBodyBytes,
		TLSHandshakeTimeout:    MaxTimeout,
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if !spec.FollowRedirects {
				return http.ErrUseLastResponse
			}
			// Close the redirect's body now, so Go doesn't wait to drain a stalled one,
			// whether the redirect is followed or refused.
			if req.Response != nil && req.Response.Body != nil {
				_ = req.Response.Body.Close()
			}
			if len(via) > MaxRedirects {
				return errTooManyRedirects
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return errBadRedirect
			}
			// Nothing about the previous hop goes to the next one.
			req.URL.User = nil
			req.Header.Del("Referer")
			req.Header.Del("Authorization")
			req.Header.Del("Cookie")
			return nil
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return fail(ErrOther, "Invalid target")
	}
	ua := r.UserAgent
	if ua == "" {
		ua = ExternalUserAgent
	}
	req.Header.Set("User-Agent", ua)

	started := time.Now()
	resp, err := client.Do(req)
	elapsed := time.Since(started)
	sslMu.Lock()
	seen := ssl
	sslMu.Unlock()
	if err != nil {
		out := classify(err, ctx)
		out.ResponseMs = ms(elapsed)
		out.SSL = seen
		return out
	}
	defer resp.Body.Close()

	code := resp.StatusCode
	out := Outcome{ResponseMs: ms(elapsed), StatusCode: &code, SSL: seen}
	if !statusOK(code, spec.ExpectedStatuses) {
		out.ErrorCode = ErrStatus
		out.Error = truncate(fmt.Sprintf("HTTP %d (expected %s)", code, describeStatuses(spec.ExpectedStatuses)))
		return out
	}

	// Without a keyword the body is never read: headers are enough.
	if spec.Keyword != "" {
		body, err := io.ReadAll(io.LimitReader(resp.Body, MaxBodyBytes))
		if err != nil {
			failed := classify(err, ctx)
			out.ErrorCode, out.Error = failed.ErrorCode, "Reading the response failed"
			if failed.ErrorCode == ErrTimeout {
				out.Error = "Timed out reading the response"
			}
			return out
		}
		found := bytes.Contains(body, []byte(spec.Keyword))
		if spec.KeywordMode == KeywordAbsent {
			if found {
				out.ErrorCode, out.Error = ErrKeyword, "Keyword found in the response"
				return out
			}
		} else if !found {
			out.ErrorCode, out.Error = ErrKeyword, "Keyword not found in the response"
			return out
		}
	}
	out.OK = true
	return out
}

func statusOK(code int, expected []int) bool {
	if len(expected) == 0 {
		return code >= 200 && code < 300
	}
	for _, e := range expected {
		if code == e {
			return true
		}
	}
	return false
}

func describeStatuses(expected []int) string {
	if len(expected) == 0 {
		return "2xx"
	}
	s := append([]int(nil), expected...)
	sort.Ints(s)
	parts := make([]string, len(s))
	for i, c := range s {
		parts[i] = strconv.Itoa(c)
	}
	return strings.Join(parts, ", ")
}
