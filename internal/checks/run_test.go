package checks

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func agentRunner() *Runner { return &Runner{Policy: AgentPolicy(), UserAgent: "test"} }

func httpSpec(target string) Spec {
	return Spec{Kind: KindHTTP, Target: target, Timeout: 3 * time.Second, FollowRedirects: true}
}

func TestHTTPStatusesAndKeywords(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = w.Write([]byte("service healthy ormo"))
		case "/created":
			w.WriteHeader(http.StatusCreated)
		case "/fail":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("secret-internal-stacktrace"))
		case "/moved":
			http.Redirect(w, r, "/ok", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	r := agentRunner()
	ctx := context.Background()

	cases := []struct {
		name     string
		spec     Spec
		ok       bool
		code     string
		status   int
		errorMsg string
	}{
		{"default 2xx", httpSpec(srv.URL + "/ok"), true, "", 200, ""},
		{"201 is 2xx", httpSpec(srv.URL + "/created"), true, "", 201, ""},
		{"503", httpSpec(srv.URL + "/fail"), false, ErrStatus, 503, "HTTP 503 (expected 2xx)"},
		{"exact list", func() Spec { s := httpSpec(srv.URL + "/fail"); s.ExpectedStatuses = []int{503, 200}; return s }(), true, "", 503, ""},
		{"exact list miss", func() Spec { s := httpSpec(srv.URL + "/created"); s.ExpectedStatuses = []int{204, 200}; return s }(), false, ErrStatus, 201, "HTTP 201 (expected 200, 204)"},
		{"keyword present", func() Spec { s := httpSpec(srv.URL + "/ok"); s.Keyword = "ormo"; return s }(), true, "", 200, ""},
		{"keyword missing", func() Spec { s := httpSpec(srv.URL + "/ok"); s.Keyword = "secretword"; return s }(), false, ErrKeyword, 200, "Keyword not found in the response"},
		{"keyword absent ok", func() Spec {
			s := httpSpec(srv.URL + "/ok")
			s.Keyword = "error"
			s.KeywordMode = KeywordAbsent
			return s
		}(), true, "", 200, ""},
		{"keyword absent hit", func() Spec {
			s := httpSpec(srv.URL + "/ok")
			s.Keyword = "healthy"
			s.KeywordMode = KeywordAbsent
			return s
		}(), false, ErrKeyword, 200, "Keyword found in the response"},
		{"follow redirect", httpSpec(srv.URL + "/moved"), true, "", 200, ""},
		{"no redirects", func() Spec { s := httpSpec(srv.URL + "/moved"); s.FollowRedirects = false; return s }(), false, ErrStatus, 302, "HTTP 302 (expected 2xx)"},
	}
	for _, c := range cases {
		out := r.Run(ctx, c.spec)
		if out.OK != c.ok || out.ErrorCode != c.code || out.Error != c.errorMsg {
			t.Errorf("%s: got ok=%v code=%q err=%q", c.name, out.OK, out.ErrorCode, out.Error)
		}
		if out.StatusCode == nil || *out.StatusCode != c.status {
			t.Errorf("%s: status %v, want %d", c.name, out.StatusCode, c.status)
		}
		if out.ResponseMs == nil {
			t.Errorf("%s: no response time", c.name)
		}
		if strings.Contains(out.Error, "secret") {
			t.Errorf("%s: error leaks the keyword or body: %q", c.name, out.Error)
		}
	}
}

func TestHTTPStopsAfterHeadersWithoutKeyword(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	started := time.Now()
	out := agentRunner().Run(context.Background(), httpSpec(srv.URL))
	if !out.OK || time.Since(started) > 2*time.Second {
		t.Fatalf("expected a quick OK from headers alone, got %+v after %s", out, time.Since(started))
	}
	withKeyword := httpSpec(srv.URL)
	withKeyword.Keyword = "x"
	withKeyword.Timeout = time.Second
	if out := agentRunner().Run(context.Background(), withKeyword); out.OK || out.ErrorCode != ErrTimeout {
		t.Fatalf("keyword check should wait for the body and time out, got %+v", out)
	}
}

func TestHTTPKeywordFailsOnTruncatedBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("status: healthy"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	for _, mode := range []string{KeywordPresent, KeywordAbsent} {
		s := httpSpec(srv.URL)
		s.Keyword, s.KeywordMode, s.Timeout = "healthy", mode, time.Second
		if mode == KeywordAbsent {
			s.Keyword = "error"
		}
		if out := agentRunner().Run(context.Background(), s); out.OK || out.ErrorCode != ErrTimeout {
			t.Errorf("%s: a body cut off by the timeout passed: %+v", mode, out)
		}
	}
}

func TestHTTPStalledRedirectBodyIsNotAwaited(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/end" {
			return
		}
		w.Header().Set("Location", "/end")
		w.WriteHeader(http.StatusFound)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer srv.Close()
	started := time.Now()
	s := httpSpec(srv.URL + "/start")
	s.Timeout = 3 * time.Second
	if out := agentRunner().Run(context.Background(), s); !out.OK || time.Since(started) > time.Second {
		t.Fatalf("got %+v after %s", out, time.Since(started))
	}
}

func TestHTTPStalledRefusedRedirectIsNotAwaited(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "ftp://example.com/")
		w.WriteHeader(http.StatusFound)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer srv.Close()
	started := time.Now()
	s := httpSpec(srv.URL)
	s.Timeout = 3 * time.Second
	if out := agentRunner().Run(context.Background(), s); out.ErrorCode != ErrOther || time.Since(started) > time.Second {
		t.Fatalf("got %+v after %s", out, time.Since(started))
	}
}

func TestBeforeDialStopsEveryHop(t *testing.T) {
	var allowed atomic.Bool
	allowed.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			allowed.Store(false)
			http.Redirect(w, r, "/end", http.StatusFound)
		}
	}))
	defer srv.Close()
	r := agentRunner()
	r.BeforeDial = func() error {
		if !allowed.Load() {
			return errors.New("lease over")
		}
		return nil
	}
	if out := r.Run(context.Background(), httpSpec(srv.URL+"/start")); out.OK {
		t.Fatalf("followed a redirect after BeforeDial refused: %+v", out)
	}
}

func TestHTTPRedirectHopsAreGuarded(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/to-metadata":
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
		case "/to-mapped":
			http.Redirect(w, r, "http://[::ffff:169.254.169.254]/latest/", http.StatusFound)
		case "/to-name":
			http.Redirect(w, r, "http://metadata.test/computeMetadata/", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/to-ftp":
			http.Redirect(w, r, "ftp://example.com/", http.StatusFound)
		}
	}))
	defer srv.Close()
	lookup := func(_ context.Context, host string) ([]netip.Addr, error) {
		if host == "metadata.test" {
			return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
		}
		return nil, &net.DNSError{Name: host, IsNotFound: true}
	}
	r := &Runner{Policy: AgentPolicy(), Lookup: lookup}
	for _, path := range []string{"/to-metadata", "/to-mapped", "/to-name"} {
		out := r.Run(context.Background(), httpSpec(srv.URL+path))
		if out.OK || out.ErrorCode != ErrBlocked {
			t.Errorf("%s: got %+v, want blocked", path, out)
		}
		if strings.Contains(out.Error, "meta-data") || strings.Contains(out.Error, "latest") {
			t.Errorf("%s: error leaks the redirect path: %q", path, out.Error)
		}
	}
	if out := r.Run(context.Background(), httpSpec(srv.URL+"/loop")); out.ErrorCode != ErrOther || !strings.Contains(out.Error, "redirects") {
		t.Errorf("loop: got %+v", out)
	}
	if out := r.Run(context.Background(), httpSpec(srv.URL+"/to-ftp")); out.ErrorCode != ErrOther {
		t.Errorf("ftp: got %+v", out)
	}
}

func TestHTTPNoRefererOrCredentialsOnRedirect(t *testing.T) {
	var gotReferer, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "http://user:pass@"+r.Host+"/end", http.StatusFound)
			return
		}
		gotReferer, gotAuth = r.Header.Get("Referer"), r.Header.Get("Authorization")
	}))
	defer srv.Close()
	out := agentRunner().Run(context.Background(), httpSpec(srv.URL+"/start"))
	if !out.OK {
		t.Fatalf("got %+v", out)
	}
	if gotReferer != "" || gotAuth != "" {
		t.Fatalf("forwarded Referer %q / Authorization %q", gotReferer, gotAuth)
	}
}

func TestHTTPIgnoresEnvironmentProxy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("http_proxy", "http://127.0.0.1:1")
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	r := &Runner{Policy: AgentPolicy(), Lookup: func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}}
	if out := r.Run(context.Background(), httpSpec(fmt.Sprintf("http://site.test:%d/", port))); !out.OK {
		t.Fatalf("went through the environment proxy: %+v", out)
	}
}

func TestExternalPolicyRefusesLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the probe reached a loopback server")
	}))
	defer srv.Close()
	r := &Runner{Policy: ExternalPolicy(nil)}
	if out := r.Run(context.Background(), httpSpec(srv.URL)); out.ErrorCode != ErrBlocked {
		t.Fatalf("got %+v", out)
	}
	tcp := Spec{Kind: KindTCP, Target: srv.Listener.Addr().String(), Timeout: time.Second}
	if out := r.Run(context.Background(), tcp); out.ErrorCode != ErrBlocked {
		t.Fatalf("tcp got %+v", out)
	}
}

func TestErrorsAreRedacted(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	out := agentRunner().Run(context.Background(), httpSpec("http://"+addr+"/private/path?token=hunter2"))
	if out.OK || out.ErrorCode != ErrRefused {
		t.Fatalf("got %+v", out)
	}
	for _, leak := range []string{"private", "hunter2", "token", addr} {
		if strings.Contains(out.Error, leak) {
			t.Fatalf("error %q leaks %q", out.Error, leak)
		}
	}
	if out := agentRunner().Run(context.Background(), httpSpec("http://user:pw@example.com/")); out.ErrorCode != ErrOther || strings.Contains(out.Error, "pw") {
		t.Fatalf("credentials: got %+v", out)
	}
}

func TestHTTPSCertificate(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())

	trusted := &Runner{Policy: AgentPolicy(), RootCAs: pool}
	out := trusted.Run(context.Background(), httpSpec(srv.URL))
	if !out.OK || out.SSL == nil {
		t.Fatalf("got %+v", out)
	}
	if !out.SSL.NotAfter.Equal(srv.Certificate().NotAfter.UTC()) || len(out.SSL.Fingerprint) != 64 {
		t.Fatalf("ssl %+v", out.SSL)
	}

	untrusted := agentRunner().Run(context.Background(), httpSpec(srv.URL))
	if untrusted.OK || untrusted.ErrorCode != ErrTLS || untrusted.SSL != nil {
		t.Fatalf("untrusted got %+v", untrusted)
	}

	// The certificate belongs to the target's own origin: a plain http target that
	// redirects to https reports none.
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL, http.StatusFound)
	}))
	defer plain.Close()
	if out := trusted.Run(context.Background(), httpSpec(plain.URL)); !out.OK || out.SSL != nil {
		t.Fatalf("redirected got %+v", out)
	}
}

func TestTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	r := agentRunner()
	if out := r.Run(context.Background(), Spec{Kind: KindTCP, Target: ln.Addr().String(), Timeout: time.Second}); !out.OK || out.ResponseMs == nil {
		t.Fatalf("got %+v", out)
	}
	closed, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := closed.Addr().String()
	_ = closed.Close()
	if out := r.Run(context.Background(), Spec{Kind: KindTCP, Target: addr, Timeout: time.Second}); out.ErrorCode != ErrRefused {
		t.Fatalf("closed got %+v", out)
	}
	for _, bad := range []string{"no-port", "host:0", "host:99999", ":80"} {
		if out := r.Run(context.Background(), Spec{Kind: KindTCP, Target: bad}); out.ErrorCode != ErrOther {
			t.Errorf("%q got %+v", bad, out)
		}
	}
	if out := r.Run(context.Background(), Spec{Kind: KindTCP, Target: "169.254.169.254:80"}); out.ErrorCode != ErrBlocked {
		t.Fatalf("metadata got %+v", out)
	}
}

func TestPingCommand(t *testing.T) {
	v4 := netip.MustParseAddr("192.168.1.1")
	v6 := netip.MustParseAddr("2606:4700:4700::1111")
	cases := []struct {
		goos string
		ip   netip.Addr
		want string
	}{
		{"linux", v4, "ping -c 1 -W 3 -- 192.168.1.1"},
		{"linux", v6, "ping -c 1 -W 3 -- 2606:4700:4700::1111"},
		{"freebsd", v4, "ping -c 1 -W 3 -- 192.168.1.1"},
		{"darwin", v4, "ping -c 1 -W 2500 192.168.1.1"},
		{"darwin", v6, "ping6 -c 1 2606:4700:4700::1111"},
		{"windows", v4, "ping -n 1 -w 2500 192.168.1.1"},
		{"windows", v6, "ping -n 1 -w 2500 2606:4700:4700::1111"},
	}
	for _, c := range cases {
		name, args := PingCommand(c.goos, c.ip, 2500*time.Millisecond)
		if got := name + " " + strings.Join(args, " "); got != c.want {
			t.Errorf("%s %s: got %q, want %q", c.goos, c.ip, got, c.want)
		}
	}
}

type fakeExec struct {
	stdout, stderr string
	err            error
	called         string
}

func (f *fakeExec) run(_ context.Context, name string, args ...string) (string, string, error) {
	f.called = name + " " + strings.Join(args, " ")
	return f.stdout, f.stderr, f.err
}

func TestPingOutcomes(t *testing.T) {
	exitErr := exec.Command("false").Run()
	cases := []struct {
		name string
		goos string
		fake fakeExec
		ok   bool
		code string
	}{
		{"linux reply", "linux", fakeExec{stdout: "64 bytes from 1.1.1.1: icmp_seq=1 ttl=57 time=12.4 ms"}, true, ""},
		{"linux no reply", "linux", fakeExec{stdout: "1 packets transmitted, 0 received", err: exitErr}, false, ErrTimeout},
		{"linux unreachable", "linux", fakeExec{stdout: "From 10.0.0.1 icmp_seq=1 Destination Host Unreachable", err: exitErr}, false, ErrUnreachable},
		{"no permission", "linux", fakeExec{stderr: "ping: socket: Operation not permitted", err: exitErr}, false, ErrUnavailable},
		{"not installed", "linux", fakeExec{err: &exec.Error{Name: "ping", Err: exec.ErrNotFound}}, false, ErrUnavailable},
		{"windows reply", "windows", fakeExec{stdout: "Reply from 1.1.1.1: bytes=32 time<1ms TTL=57"}, true, ""},
		{"windows unreachable exit 0", "windows", fakeExec{stdout: "Reply from 10.0.0.1: Destination host unreachable."}, false, ErrUnreachable},
		{"windows timeout", "windows", fakeExec{stdout: "Request timed out.", err: exitErr}, false, ErrTimeout},
		{"windows ipv6 reply", "windows", fakeExec{stdout: "Reply from 2606:4700:4700::1111: time=12ms"}, true, ""},
		{"windows ipv6 unreachable", "windows", fakeExec{stdout: "Reply from fe80::1: Destination host unreachable."}, false, ErrUnreachable},
	}
	for _, c := range cases {
		f := c.fake
		r := &Runner{Policy: AgentPolicy(), Exec: f.run, GOOS: c.goos}
		out := r.Run(context.Background(), Spec{Kind: KindPing, Target: "1.1.1.1", Timeout: time.Second})
		if out.OK != c.ok || out.ErrorCode != c.code {
			t.Errorf("%s: got %+v", c.name, out)
		}
		if c.ok && out.ResponseMs == nil {
			t.Errorf("%s: no time", c.name)
		}
	}
	f := &fakeExec{}
	r := &Runner{Policy: AgentPolicy(), Exec: f.run}
	if out := r.Run(context.Background(), Spec{Kind: KindPing, Target: "169.254.169.254"}); out.ErrorCode != ErrBlocked || f.called != "" {
		t.Fatalf("metadata ping: %+v, ran %q", out, f.called)
	}
	r.Lookup = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("192.168.1.5")}, nil
	}
	r.GOOS = "linux"
	if out := r.Run(context.Background(), Spec{Kind: KindPing, Target: "nas.lan", Timeout: time.Second}); !out.OK || !strings.HasSuffix(f.called, "-- 192.168.1.5") {
		t.Fatalf("name ping: %+v, ran %q", out, f.called)
	}
	for _, bad := range []string{"-c 100 host", "", "http://x", "a/b"} {
		if out := r.Run(context.Background(), Spec{Kind: KindPing, Target: bad}); out.ErrorCode != ErrOther {
			t.Errorf("%q: %+v", bad, out)
		}
	}
}

func TestClassifyDNS(t *testing.T) {
	r := &Runner{Policy: AgentPolicy(), Lookup: func(_ context.Context, host string) ([]netip.Addr, error) {
		return nil, &net.DNSError{Name: host, Err: "no such host", IsNotFound: true}
	}}
	out := r.Run(context.Background(), httpSpec("http://nowhere.test/x"))
	if out.ErrorCode != ErrDNS || out.Error != "Host name not found" {
		t.Fatalf("got %+v", out)
	}
	if o := classify(errors.New("weird"), nil); o.ErrorCode != ErrOther || o.Error != "Request failed" {
		t.Fatalf("got %+v", o)
	}
}
