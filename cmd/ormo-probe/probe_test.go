package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/liammews/ormo-agent/internal/checks"
)

func init() {
	errorBackoffMin = 10 * time.Millisecond
	authBackoff = 200 * time.Millisecond
	resultRetryMin = 20 * time.Millisecond
}

// fakeOrmo serves the probe API from scripted handlers.
type fakeOrmo struct {
	mu        sync.Mutex
	attempts  int
	polls     []pollRequest
	posts     []resultsRequest
	pollReply func(n int) (int, any)
	ackReply  func(n int, req resultsRequest) (int, any)
}

func (f *fakeOrmo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.attempts++
	f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer prb_test" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	var status int
	var body any
	switch r.URL.Path {
	case "/v1/probe/poll":
		var req pollRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.polls = append(f.polls, req)
		n := len(f.polls)
		f.mu.Unlock()
		status, body = f.pollReply(n)
	case "/v1/probe/results":
		var req resultsRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.posts = append(f.posts, req)
		n := len(f.posts)
		f.mu.Unlock()
		if f.ackReply != nil {
			status, body = f.ackReply(n, req)
		} else {
			ids := []string{}
			for _, res := range req.Results {
				ids = append(ids, res.JobID)
			}
			status, body = 200, resultsResponse{Acked: ids}
		}
	default:
		f.mu.Unlock()
		status = 404
	}
	w.WriteHeader(status)
	if body != nil {
		_ = json.NewEncoder(w).Encode(body)
	}
}

func (f *fakeOrmo) snapshot() ([]pollRequest, []resultsRequest) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]pollRequest(nil), f.polls...), append([]resultsRequest(nil), f.posts...)
}

func idle(n int) (int, any) {
	time.Sleep(20 * time.Millisecond)
	return 200, pollResponse{HeldMs: 20}
}

func startProbe(t *testing.T, ormo *fakeOrmo, token string) (context.CancelFunc, chan struct{}) {
	t.Helper()
	srv := httptest.NewServer(ormo)
	t.Cleanup(srv.Close)
	p := newProbe(config{baseURL: srv.URL, probeID: "lon-1", token: token, concurrency: 2})
	p.selfAddrs = func() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("192.0.2.10")}, nil }
	// Tests reach local servers, which the external policy refuses.
	p.newRunner = func([]netip.Addr) *checks.Runner { return &checks.Runner{Policy: checks.AgentPolicy()} }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("probe didn't stop")
		}
	})
	return cancel, done
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestProbeRunsJobsAndPostsResults(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == "" {
			t.Error("no user agent")
		}
		_, _ = w.Write([]byte("all good"))
	}))
	defer target.Close()
	ormo := &fakeOrmo{pollReply: func(n int) (int, any) {
		if n == 1 {
			return 200, pollResponse{HeldMs: 0, Jobs: []job{
				{JobID: "job_1", RoundID: "rnd_1", CheckID: "chk_1", Generation: 3, Attempt: "primary",
					Spec: jobSpec{Kind: "http", Target: target.URL + "/x?secret=1", Keyword: "good", FollowRedirects: true}, TimeoutMs: 2000, DeadlineInMs: 5000},
				{JobID: "job_2", RoundID: "rnd_1", CheckID: "chk_2", Generation: 1, Attempt: "confirm",
					Spec: jobSpec{Kind: "tcp", Target: "127.0.0.1:1"}, TimeoutMs: 1000, DeadlineInMs: 4000},
			}}
		}
		return idle(n)
	}}
	startProbe(t, ormo, "prb_test")
	eventually(t, "two results", func() bool {
		_, posts := ormo.snapshot()
		n := 0
		for _, p := range posts {
			n += len(p.Results)
		}
		return n == 2
	})
	polls, posts := ormo.snapshot()
	got := map[string]jobResult{}
	for _, p := range posts {
		if p.ProbeID != "lon-1" {
			t.Fatalf("probe id %q", p.ProbeID)
		}
		for _, r := range p.Results {
			got[r.JobID] = r
		}
	}
	if r := got["job_1"]; !r.OK || r.RoundID != "rnd_1" || r.CheckID != "chk_1" || r.Generation != 3 || r.Attempt != "primary" || r.StatusCode == nil || *r.StatusCode != 200 {
		t.Fatalf("job_1 %+v", r)
	}
	if r := got["job_2"]; r.OK || r.ErrorCode != checks.ErrRefused || r.Attempt != "confirm" || strings.Contains(r.Error, "127.0.0.1") {
		t.Fatalf("job_2 %+v", r)
	}
	first := polls[0]
	if first.ProbeID != "lon-1" || first.Capacity != 2 || first.SentAt == "" || first.LastRttMs != nil {
		t.Fatalf("first poll %+v", first)
	}
	eventually(t, "a poll with an RTT", func() bool {
		polls, _ := ormo.snapshot()
		return len(polls) >= 2 && polls[len(polls)-1].LastRttMs != nil
	})
}

func TestProbeResendsUnackedResults(t *testing.T) {
	ormo := &fakeOrmo{
		pollReply: func(n int) (int, any) {
			if n == 1 {
				return 200, pollResponse{Jobs: []job{{JobID: "job_lost", CheckID: "chk_1", Spec: jobSpec{Kind: "tcp", Target: "127.0.0.1:1"}, TimeoutMs: 1000, DeadlineInMs: 3000}}}
			}
			return idle(n)
		},
		ackReply: func(n int, req resultsRequest) (int, any) {
			switch n {
			case 1:
				return 502, nil
			case 2:
				return 200, resultsResponse{Acked: []string{}}
			default:
				return 200, resultsResponse{Acked: []string{req.Results[0].JobID}}
			}
		},
	}
	startProbe(t, ormo, "prb_test")
	eventually(t, "the result to be acknowledged", func() bool {
		_, posts := ormo.snapshot()
		return len(posts) >= 3
	})
	time.Sleep(200 * time.Millisecond)
	_, posts := ormo.snapshot()
	if len(posts) != 3 {
		t.Fatalf("posted %d times after the ack", len(posts))
	}
	for _, p := range posts {
		if len(p.Results) != 1 || p.Results[0].JobID != "job_lost" {
			t.Fatalf("post %+v", p)
		}
	}
}

func TestProbeBacksOffOnRejectedToken(t *testing.T) {
	ormo := &fakeOrmo{pollReply: idle}
	startProbe(t, ormo, "prb_wrong")
	time.Sleep(500 * time.Millisecond)
	ormo.mu.Lock()
	attempts := ormo.attempts
	ormo.mu.Unlock()
	// authBackoff is 200 ms here (jittered to 100-200 ms): a handful, not a spin.
	if attempts < 1 || attempts > 6 {
		t.Fatalf("%d polls in 500 ms with a rejected token", attempts)
	}
}

func TestProbeReportsJobsItCouldNotStartInTime(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(700 * time.Millisecond)
	}))
	defer slow.Close()
	var jobs []job
	for i := 0; i < 3; i++ {
		jobs = append(jobs, job{JobID: "job_" + string(rune('a'+i)), CheckID: "chk", Spec: jobSpec{Kind: "http", Target: slow.URL}, TimeoutMs: 2000, DeadlineInMs: 400})
	}
	ormo := &fakeOrmo{pollReply: func(n int) (int, any) {
		if n == 1 {
			return 200, pollResponse{Jobs: jobs}
		}
		return idle(n)
	}}
	startProbe(t, ormo, "prb_test")
	eventually(t, "three results", func() bool {
		_, posts := ormo.snapshot()
		n := 0
		for _, p := range posts {
			n += len(p.Results)
		}
		return n == 3
	})
	_, posts := ormo.snapshot()
	codes := map[string]int{}
	for _, p := range posts {
		for _, r := range p.Results {
			codes[r.ErrorCode]++
		}
	}
	// Concurrency 2: two run and hit the deadline, the third never gets a slot.
	if codes[checks.ErrTimeout] != 2 || codes[checks.ErrUnavailable] != 1 {
		t.Fatalf("codes %v", codes)
	}
}

// Fresh results go out even while older ones keep failing to be acknowledged.
func TestProbeFreshResultsDontWaitBehindRetries(t *testing.T) {
	var mu sync.Mutex
	acks := 0
	ormo := &fakeOrmo{
		pollReply: func(n int) (int, any) {
			if n <= 3 {
				return 200, pollResponse{Jobs: []job{{JobID: fmt.Sprintf("job_%d", n), CheckID: "chk", Spec: jobSpec{Kind: "tcp", Target: "127.0.0.1:1"}, TimeoutMs: 1000, DeadlineInMs: 3000}}}
			}
			return idle(n)
		},
		ackReply: func(n int, req resultsRequest) (int, any) {
			// job_1 is never acknowledged; everything else is.
			ids := []string{}
			for _, r := range req.Results {
				if r.JobID != "job_1" {
					ids = append(ids, r.JobID)
					mu.Lock()
					acks++
					mu.Unlock()
				}
			}
			return 200, resultsResponse{Acked: ids}
		},
	}
	startProbe(t, ormo, "prb_test")
	eventually(t, "job_2 and job_3 acknowledged", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return acks >= 2
	})
	time.Sleep(150 * time.Millisecond)
	_, posts := ormo.snapshot()
	retries := 0
	for _, p := range posts {
		for _, r := range p.Results {
			if r.JobID == "job_1" {
				retries++
			}
		}
	}
	// Backoff from 20 ms doubling: a handful of tries, not one per post.
	if retries < 2 || retries > 6 {
		t.Fatalf("job_1 sent %d times", retries)
	}
}

// Retries stuck on a stalled Ormo never take the last post slot from a fresh result.
func TestProbeFreshResultGetsASlotWhileRetriesStall(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	var mu sync.Mutex
	freshAcked := false
	seen := map[string]bool{}
	jobs := func(prefix string, n int) []job {
		var out []job
		for i := 0; i < n; i++ {
			out = append(out, job{JobID: fmt.Sprintf("%s_%d", prefix, i), CheckID: "chk", Spec: jobSpec{Kind: "tcp", Target: "127.0.0.1:1"}, TimeoutMs: 1000, DeadlineInMs: 3000})
		}
		return out
	}
	ormo := &fakeOrmo{
		pollReply: func(n int) (int, any) {
			switch n {
			case 1:
				return 200, pollResponse{Jobs: jobs("old", 60)}
			case 6:
				return 200, pollResponse{Jobs: jobs("fresh", 1)}
			}
			return idle(n)
		},
		ackReply: func(n int, req resultsRequest) (int, any) {
			if strings.HasPrefix(req.Results[0].JobID, "fresh") {
				mu.Lock()
				freshAcked = true
				mu.Unlock()
				return 200, resultsResponse{Acked: []string{req.Results[0].JobID}}
			}
			// First sends fail at once; every resend hangs, as if Ormo had stalled.
			mu.Lock()
			resend := seen[req.Results[0].JobID]
			for _, r := range req.Results {
				seen[r.JobID] = true
			}
			mu.Unlock()
			if resend {
				<-release
			}
			return 502, nil
		},
	}
	startProbe(t, ormo, "prb_test")
	eventually(t, "the fresh result to be acknowledged", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return freshAcked
	})
}

func TestProbeWaitsForItsOwnAddresses(t *testing.T) {
	ormo := &fakeOrmo{pollReply: idle}
	srv := httptest.NewServer(ormo)
	defer srv.Close()
	p := newProbe(config{baseURL: srv.URL, probeID: "lon-1", token: "prb_test", concurrency: 1})
	p.selfAddrs = func() ([]netip.Addr, error) { return nil, errors.New("netlink not allowed") }
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	p.Run(ctx)
	if polls, _ := ormo.snapshot(); len(polls) != 0 {
		t.Fatalf("polled %d times without knowing its own addresses", len(polls))
	}
	// A later failure keeps the last good list.
	good := netip.MustParseAddr("203.0.114.9")
	p.selfAddrs = func() ([]netip.Addr, error) { return []netip.Addr{good}, nil }
	if !p.refreshSelf() {
		t.Fatal("refresh failed")
	}
	p.selfAddrs = func() ([]netip.Addr, error) { return nil, errors.New("gone") }
	p.refreshSelf()
	if out := p.runner.Load().Run(context.Background(), checks.Spec{Kind: "tcp", Target: "203.0.114.9:443"}); out.ErrorCode != checks.ErrBlocked {
		t.Fatalf("own address not blocked after a failed refresh: %+v", out)
	}
}

func TestOrmoCanaryUsesTrustedPolicy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	list := canaries(srv.URL)
	out := runCanaries(context.Background(), externalRunner(nil), list[2:])
	if !out[0].OK {
		t.Fatalf("local Ormo canary: %+v", out[0])
	}
}

func TestLoadConfig(t *testing.T) {
	env := map[string]string{"ORMO_URL": "https://stage.ormo.dev/", "PROBE_ID": "lon-1", "PROBE_TOKEN": "prb_abc"}
	get := func(k string) string { return env[k] }
	cfg, err := loadConfig(get)
	if err != nil || cfg.baseURL != "https://stage.ormo.dev" || cfg.concurrency != 32 {
		t.Fatalf("%+v %v", cfg, err)
	}
	for k, v := range map[string]string{"ORMO_URL": "http://stage.ormo.dev", "PROBE_TOKEN": "abc", "PROBE_ID": "", "PROBE_CONCURRENCY": "0"} {
		old := env[k]
		env[k] = v
		if _, err := loadConfig(get); err == nil {
			t.Errorf("%s=%q accepted", k, v)
		}
		env[k] = old
	}
	env["ORMO_URL"] = "http://127.0.0.1:4100"
	if _, err := loadConfig(get); err != nil {
		t.Fatalf("local dev URL refused: %v", err)
	}
}
