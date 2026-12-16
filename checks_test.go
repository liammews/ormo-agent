package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/liammews/ormo-agent/internal/checks"
)

func init() {
	firstCheckDelay = func(time.Duration) time.Duration { return 0 }
	recheckDelay = 10 * time.Millisecond
}

// fakeChecks hands out scripted outcomes and counts runs per target.
type fakeChecks struct {
	mu      sync.Mutex
	runs    map[string]int
	outcome func(spec checks.Spec, n int) checks.Outcome
}

func (f *fakeChecks) run(_ context.Context, spec checks.Spec) checks.Outcome {
	f.mu.Lock()
	f.runs[spec.Target]++
	n := f.runs[spec.Target]
	f.mu.Unlock()
	if f.outcome != nil {
		return f.outcome(spec, n)
	}
	ms := 3
	return checks.Outcome{OK: true, ResponseMs: &ms}
}

func (f *fakeChecks) count(target string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runs[target]
}

func newFake() *fakeChecks { return &fakeChecks{runs: map[string]int{}} }

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func tcpCheck(id string, gen int64, target string) AssignedCheck {
	return AssignedCheck{ID: id, Generation: gen, Kind: "tcp", Target: target, IntervalSec: 30, TimeoutMs: 2000}
}

func TestLeaseExpiryStopsChecks(t *testing.T) {
	f := newFake()
	r := newCheckRunner(context.Background(), f.run)
	defer r.Stop()
	r.Apply(&CheckAssignment{Checks: []AssignedCheck{tcpCheck("chk_a", 1, "a:1")}}, 150*time.Millisecond)
	waitFor(t, "first run", func() bool { return f.count("a:1") == 1 })
	if r.Running() != 1 {
		t.Fatalf("running %d", r.Running())
	}
	waitFor(t, "lease expiry", func() bool { return r.Running() == 0 })
}

func TestRenewalKeepsChecksAndGenerationRestarts(t *testing.T) {
	f := newFake()
	r := newCheckRunner(context.Background(), f.run)
	defer r.Stop()
	a := &CheckAssignment{Checks: []AssignedCheck{tcpCheck("chk_a", 1, "a:1")}}
	r.Apply(a, 150*time.Millisecond)
	waitFor(t, "first run", func() bool { return f.count("a:1") == 1 })
	// Renewed before it ends: still running past the first lease, and not restarted.
	time.Sleep(100 * time.Millisecond)
	r.Apply(a, time.Minute)
	time.Sleep(150 * time.Millisecond)
	if r.Running() != 1 || f.count("a:1") != 1 {
		t.Fatalf("running %d, runs %d", r.Running(), f.count("a:1"))
	}
	// A new generation restarts the check, which runs again at once.
	r.Apply(&CheckAssignment{Checks: []AssignedCheck{tcpCheck("chk_a", 2, "a:1")}}, time.Minute)
	waitFor(t, "restart", func() bool { return f.count("a:1") == 2 })
	// Dropped from the assignment: stopped.
	r.Apply(&CheckAssignment{}, time.Minute)
	if r.Running() != 0 {
		t.Fatalf("running %d", r.Running())
	}
	// A zero lease stops everything.
	r.Apply(a, time.Minute)
	waitFor(t, "running again", func() bool { return r.Running() == 1 })
	r.Apply(a, 0)
	if r.Running() != 0 {
		t.Fatal("zero lease left checks running")
	}
}

// The lease timer stops while a machine sleeps; the wall clock catches it.
func TestLeaseEndsByWallClockAfterSleep(t *testing.T) {
	f := newFake()
	r := newCheckRunner(context.Background(), f.run)
	defer r.Stop()
	var slept atomic.Int64
	r.now = func() time.Time { return time.Now().Add(time.Duration(slept.Load())) }
	r.Apply(&CheckAssignment{Checks: []AssignedCheck{tcpCheck("chk_a", 1, "a:1")}}, time.Hour)
	waitFor(t, "first run", func() bool { return f.count("a:1") == 1 })
	slept.Store(int64(2 * time.Hour))
	if r.leaseHolds() || r.Running() != 0 {
		t.Fatal("ran past the lease's wall-clock end")
	}
}

func TestResultFromCancelledRunIsNotQueued(t *testing.T) {
	r := newCheckRunner(context.Background(), newFake().run)
	r.leaseEnd = time.Now().Add(time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.push(ctx, queuedResult("chk_a", 1))
	if r.Take(50) != nil {
		t.Fatal("queued a result after its run was cancelled")
	}
}

func TestCheckLeaseUsesServerClock(t *testing.T) {
	server := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	skewedLocal := server.Add(2 * time.Hour)
	a := &CheckAssignment{LeaseUntil: server.Add(90 * time.Second).Format(time.RFC3339Nano)}
	if got := checkLease(a, server, skewedLocal); got != 90*time.Second {
		t.Fatalf("got %s", got)
	}
	if got := checkLease(a, time.Time{}, server.Add(30*time.Second)); got != 60*time.Second {
		t.Fatalf("without Date: got %s", got)
	}
	if got := checkLease(&CheckAssignment{LeaseUntil: server.Add(48 * time.Hour).Format(time.RFC3339)}, server, server); got != maxCheckLease {
		t.Fatalf("not capped: %s", got)
	}
	for _, bad := range []string{"", "tomorrow", server.Add(-time.Second).Format(time.RFC3339)} {
		if got := checkLease(&CheckAssignment{LeaseUntil: bad}, server, server); got != 0 {
			t.Fatalf("%q: got %s", bad, got)
		}
	}
}

func TestRecheckCountsAsOneRun(t *testing.T) {
	f := newFake()
	f.outcome = func(spec checks.Spec, n int) checks.Outcome {
		switch spec.Target {
		case "flaky:1":
			if n == 1 {
				return checks.Outcome{ErrorCode: checks.ErrTimeout, Error: "Timed out"}
			}
			return checks.Outcome{OK: true}
		case "down:1":
			return checks.Outcome{ErrorCode: checks.ErrRefused, Error: "Connection refused"}
		default:
			return checks.Outcome{ErrorCode: checks.ErrBlocked, Error: "nope"}
		}
	}
	r := newCheckRunner(context.Background(), f.run)
	defer r.Stop()
	r.Apply(&CheckAssignment{Checks: []AssignedCheck{
		tcpCheck("chk_flaky", 4, "flaky:1"), tcpCheck("chk_down", 1, "down:1"), tcpCheck("chk_meta", 1, "meta:1"),
	}}, time.Minute)
	var got []CheckResult
	waitFor(t, "three results", func() bool { got = append(got, r.Take(50)...); return len(got) == 3 })
	by := map[string]CheckResult{}
	seqs := map[uint64]bool{}
	for _, res := range got {
		by[res.ID] = res
		seqs[res.RunSeq] = true
		if res.BootNonce != r.nonce || len(res.BootNonce) != 16 {
			t.Fatalf("nonce %q", res.BootNonce)
		}
		if _, err := time.Parse(time.RFC3339Nano, res.CheckedAt); err != nil {
			t.Fatal(err)
		}
	}
	if len(seqs) != 3 {
		t.Fatalf("runSeq not unique: %+v", got)
	}
	if res := by["chk_flaky"]; !res.OK || !res.Retried || res.Generation != 4 || f.count("flaky:1") != 2 {
		t.Fatalf("flaky: %+v", res)
	}
	if res := by["chk_down"]; res.OK || !res.Retried || res.ErrorCode != checks.ErrRefused || f.count("down:1") != 2 {
		t.Fatalf("down: %+v", res)
	}
	if res := by["chk_meta"]; res.Retried || f.count("meta:1") != 1 {
		t.Fatalf("blocked was re-checked: %+v", res)
	}
}

func queuedResult(id string, seq uint64) CheckResult {
	return CheckResult{ID: id, RunSeq: seq, OK: true}
}

func TestResultQueueIsPerCheckAndReportsDrops(t *testing.T) {
	r := newCheckRunner(context.Background(), newFake().run)
	r.leaseEnd = time.Now().Add(time.Hour)
	var seq uint64
	for i := 0; i < maxQueuedPerCheck+5; i++ {
		seq++
		r.push(context.Background(), queuedResult("chk_busy", seq))
		if i%5 == 0 {
			seq++
			r.push(context.Background(), queuedResult("chk_quiet", seq))
		}
	}
	first := r.Take(10)
	if len(first) != 10 {
		t.Fatalf("took %d", len(first))
	}
	for i := 1; i < len(first); i++ {
		if first[i].RunSeq <= first[i-1].RunSeq {
			t.Fatal("not oldest first")
		}
	}
	var busyDropped, quietDropped int
	for _, res := range first {
		if res.ID == "chk_busy" {
			busyDropped += res.Dropped
		} else {
			quietDropped += res.Dropped
		}
	}
	if busyDropped != 5 || quietDropped != 0 {
		t.Fatalf("dropped busy=%d quiet=%d", busyDropped, quietDropped)
	}
	rest := r.Take(100)
	if len(first)+len(rest) != maxQueuedPerCheck+5 {
		t.Fatalf("total %d", len(first)+len(rest))
	}
	for _, res := range rest {
		if res.Dropped != 0 {
			t.Fatal("drop reported twice")
		}
	}
}

func TestReturnBacksOffAndKeepsDropCounts(t *testing.T) {
	now := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	r := newCheckRunner(context.Background(), newFake().run)
	r.now = func() time.Time { return now }
	r.leaseEnd = now.Add(24 * time.Hour)
	r.push(context.Background(), queuedResult("chk_a", 1))
	batch := r.Take(50)
	batch[0].Dropped = 2
	r.Return(batch, 0)
	if got := r.Take(50); got != nil {
		t.Fatal("no back-off after a failed delivery")
	}
	now = now.Add(5 * time.Second)
	again := r.Take(50)
	if len(again) != 1 || again[0].Dropped != 2 {
		t.Fatalf("got %+v", again)
	}
	r.Return(again, 0)
	now = now.Add(9 * time.Second)
	if r.Take(50) != nil {
		t.Fatal("second failure should wait 10 s")
	}
	now = now.Add(time.Second)
	third := r.Take(50)
	r.Return(third, 10*time.Minute)
	now = now.Add(9 * time.Minute)
	if r.Take(50) != nil {
		t.Fatal("Retry-After ignored or capped")
	}
	now = now.Add(time.Minute)
	got := r.Take(50)
	if len(got) != 1 {
		t.Fatalf("got %+v", got)
	}
	r.Return(got, 0)
	r.Delivered()
	if len(r.Take(50)) != 1 {
		t.Fatal("Delivered didn't end the back-off")
	}
}

func TestResultAfterLeaseEndIsDropped(t *testing.T) {
	r := newCheckRunner(context.Background(), newFake().run)
	r.leaseEnd = time.Now().Add(-time.Second)
	r.push(context.Background(), queuedResult("chk_a", 1))
	if r.Take(50) != nil {
		t.Fatal("queued a result finished after the lease ended")
	}
}

func TestRevokeStopsAndForgets(t *testing.T) {
	f := newFake()
	r := newCheckRunner(context.Background(), f.run)
	defer r.Stop()
	r.Apply(&CheckAssignment{Checks: []AssignedCheck{tcpCheck("chk_a", 1, "a:1")}}, time.Minute)
	waitFor(t, "first run", func() bool { return f.count("a:1") == 1 })
	r.Revoke()
	if r.Running() != 0 || r.Take(50) != nil {
		t.Fatal("revoke left checks or results")
	}
}

func TestToSpec(t *testing.T) {
	ok := AssignedCheck{ID: "chk_1", Kind: "http", Target: "https://x", TimeoutMs: 5000, Keyword: "up", KeywordMode: "absent", FollowRedirects: true, ExpectedStatuses: []int{200, 204}}
	spec, valid := toSpec(ok)
	if !valid || spec.Timeout != 5*time.Second || spec.KeywordMode != checks.KeywordAbsent || !spec.FollowRedirects || len(spec.ExpectedStatuses) != 2 {
		t.Fatalf("got %+v", spec)
	}
	for _, bad := range []AssignedCheck{
		{ID: "chk_ssl", Kind: "ssl", Target: "x"},
		{ID: "", Kind: "tcp", Target: "x:1"},
		{ID: "chk_kw", Kind: "http", Target: "https://x", Keyword: strings.Repeat("k", 201)},
	} {
		if _, valid := toSpec(bad); valid {
			t.Errorf("accepted %+v", bad)
		}
	}
	if d := checkInterval(AssignedCheck{IntervalSec: 5}); d != 30*time.Second {
		t.Fatalf("interval floor: %s", d)
	}
}

func TestDeliveryErrorClassification(t *testing.T) {
	cases := []struct {
		err   error
		retry bool
		auth  bool
	}{
		{errors.New("post heartbeat: connection refused"), true, false},
		{&ingestHTTPError{Status: 429}, true, false},
		{&ingestHTTPError{Status: 502}, true, false},
		{&ingestHTTPError{Status: 400}, false, false},
		{&ingestHTTPError{Status: 413}, false, false},
		{&ingestHTTPError{Status: 401}, false, true},
		{&ingestHTTPError{Status: 403}, false, true},
		{errUnreadableReply, false, false},
	}
	for _, c := range cases {
		if isRetryableDelivery(c.err) != c.retry || isAuthRejected(c.err) != c.auth {
			t.Errorf("%v: retry=%v auth=%v", c.err, isRetryableDelivery(c.err), isAuthRejected(c.err))
		}
	}
}

func TestSenderReplyHandling(t *testing.T) {
	var reply string
	var status int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	}))
	defer srv.Close()
	s := NewSender(Config{Endpoint: srv.URL, Token: "t"})

	status = 200
	reply = `{"intervalSec":10,"checks":[{"id":"legacy","kind":"tcp","target":"x:1"}]}`
	got, err := s.Send(context.Background(), HeartbeatPayload{})
	if err != nil || got.ChecksV2 != nil || got.ServerTime.IsZero() {
		t.Fatalf("legacy reply: %+v %v", got, err)
	}

	reply = `{"intervalSec":10,"checksV2":{"leaseUntil":"2026-12-16T09:01:30Z","checks":[{"id":"chk_1","generation":3,"kind":"http","target":"https://x","intervalSec":60,"timeoutMs":5000,"expectedStatuses":null,"keyword":null,"keywordMode":null,"followRedirects":true}]}}`
	got, err = s.Send(context.Background(), HeartbeatPayload{})
	if err != nil || got.ChecksV2 == nil || len(got.ChecksV2.Checks) != 1 || got.ChecksV2.Checks[0].Generation != 3 {
		t.Fatalf("v2 reply: %+v %v", got, err)
	}

	reply = `{"intervalSec":10,"pad":"` + strings.Repeat("x", maxReplyBytes) + `"}`
	if got, err = s.Send(context.Background(), HeartbeatPayload{}); got != nil || !errors.Is(err, errUnreadableReply) {
		t.Fatalf("oversized reply: %+v %v", got, err)
	}
	reply = "not json"
	if _, err = s.Send(context.Background(), HeartbeatPayload{}); !errors.Is(err, errUnreadableReply) {
		t.Fatalf("bad reply: %v", err)
	}

	status, reply = 429, `{"error":"Rate limit exceeded"}`
	_, err = s.Send(context.Background(), HeartbeatPayload{})
	var httpErr *ingestHTTPError
	if !errors.As(err, &httpErr) || httpErr.RetryAfter != 30*time.Second {
		t.Fatalf("429: %v", err)
	}
}

// End to end through the heartbeat loop: the capability goes out, an assignment runs,
// results come back with the contract's fields, and a 401 stops the checks.
func TestHeartbeatCheckContract(t *testing.T) {
	oldInteractive := isInteractive
	isInteractive = func() bool { return true }
	defer func() { isInteractive = oldInteractive }()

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

	type beat struct {
		Checks       *CheckCapability `json:"checks"`
		CheckResults []CheckResult    `json:"checkResults"`
	}
	var mu sync.Mutex
	var beats []beat
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b beat
		_ = json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		beats = append(beats, b)
		mu.Unlock()
		switch n.Add(1) {
		case 1:
			lease := time.Now().Add(time.Minute).UTC().Format(time.RFC3339)
			_, _ = w.Write([]byte(`{"intervalSec":5,"checksV2":{"leaseUntil":"` + lease + `","checks":[{"id":"chk_tcp","generation":7,"kind":"tcp","target":"` + ln.Addr().String() + `","intervalSec":30,"timeoutMs":2000,"expectedStatuses":null,"keyword":null,"keywordMode":null,"followRedirects":true}]}}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"Unknown device token"}`))
		}
	}))
	defer srv.Close()

	p := &agentProgram{cfg: Config{
		Endpoint: srv.URL + "/v1/ingest",
		Token:    "test",
		DeviceID: "test-device",
		Interval: 5 * time.Second,
		StateDir: t.TempDir(),
	}}
	if err := p.Start(nil); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Stop(nil) }()

	waitFor(t, "the assigned check to run", func() bool {
		c := p.checks.Load()
		return c != nil && c.Running() == 1
	})
	deadline := time.Now().Add(10 * time.Second)
	for n.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("no second heartbeat")
		}
		time.Sleep(20 * time.Millisecond)
	}
	waitFor(t, "the 401 to stop the checks", func() bool { return p.checks.Load().Running() == 0 })

	mu.Lock()
	defer mu.Unlock()
	if c := beats[0].Checks; c == nil || c.Protocol != 2 || !c.Enabled {
		t.Fatalf("capability %+v", c)
	}
	if len(beats[1].CheckResults) != 1 {
		t.Fatalf("results %+v", beats[1].CheckResults)
	}
	res := beats[1].CheckResults[0]
	if res.ID != "chk_tcp" || res.Generation != 7 || !res.OK || res.RunSeq == 0 || res.BootNonce == "" || res.ResponseMs == nil {
		t.Fatalf("result %+v", res)
	}
}

func TestNoChecksAdvertisesDisabled(t *testing.T) {
	oldInteractive := isInteractive
	isInteractive = func() bool { return true }
	defer func() { isInteractive = oldInteractive }()
	got := make(chan *CheckCapability, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Checks *CheckCapability `json:"checks"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		select {
		case got <- b.Checks:
		default:
		}
		lease := time.Now().Add(time.Minute).UTC().Format(time.RFC3339)
		_, _ = w.Write([]byte(`{"checksV2":{"leaseUntil":"` + lease + `","checks":[{"id":"chk_x","generation":1,"kind":"tcp","target":"127.0.0.1:9","intervalSec":30,"timeoutMs":1000}]}}`))
	}))
	defer srv.Close()
	p := &agentProgram{cfg: Config{Endpoint: srv.URL, Token: "t", DeviceID: "d", Interval: 5 * time.Second, StateDir: t.TempDir(), NoChecks: true, Once: true}}
	p.runLoop(context.Background())
	c := <-got
	if c == nil || c.Protocol != 2 || c.Enabled {
		t.Fatalf("capability %+v", c)
	}
	if p.checks.Load().Running() != 0 {
		t.Fatal("ran a check under -no-checks")
	}
}
