package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	mrand "math/rand/v2"
	"net/http"
	"net/netip"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/liammews/ormo-agent/internal/checks"
)

// Wire types for POST /v1/probe/poll and POST /v1/probe/results.

type pollRequest struct {
	ProbeID string `json:"probeId"`
	Version string `json:"version"`
	// This probe's clock when it sent the poll.
	SentAt string `json:"sentAt"`
	// Round trip of the previous exchange with Ormo, minus any long-poll hold.
	LastRttMs *int64 `json:"lastRttMs,omitempty"`
	// Whether the kernel says NTP has the clock in sync; absent when unknown.
	ClockSynced *bool `json:"clockSynced,omitempty"`
	Running     int   `json:"running"`
	Capacity    int   `json:"capacity"`
	// The latest canary results (at most one per canary).
	Canaries []canaryResult `json:"canaries,omitempty"`
}

type pollResponse struct {
	Jobs []job `json:"jobs"`
	// How long Ormo held the poll before answering.
	HeldMs int64 `json:"heldMs"`
	// Optional: wait this long before polling again.
	RetryInMs int64 `json:"retryInMs,omitempty"`
}

type jobSpec struct {
	Kind             string `json:"kind"`
	Target           string `json:"target"`
	ExpectedStatuses []int  `json:"expectedStatuses"`
	Keyword          string `json:"keyword"`
	KeywordMode      string `json:"keywordMode"`
	FollowRedirects  bool   `json:"followRedirects"`
}

type job struct {
	JobID      string  `json:"jobId"`
	RoundID    string  `json:"roundId"`
	CheckID    string  `json:"checkId"`
	Generation int64   `json:"generation"`
	Attempt    string  `json:"attempt"`
	Spec       jobSpec `json:"spec"`
	TimeoutMs  int     `json:"timeoutMs"`
	// The result is due this long after the job was handed out.
	DeadlineInMs int64 `json:"deadlineInMs"`
}

type jobResult struct {
	JobID      string `json:"jobId"`
	RoundID    string `json:"roundId"`
	CheckID    string `json:"checkId"`
	Generation int64  `json:"generation"`
	Attempt    string `json:"attempt"`
	OK         bool   `json:"ok"`
	ResponseMs *int   `json:"responseMs,omitempty"`
	StatusCode *int   `json:"statusCode,omitempty"`
	ErrorCode  string `json:"errorCode,omitempty"`
	Error      string `json:"error,omitempty"`
	// From receiving the job to starting it, and from starting to finishing.
	QueuedMs       int64   `json:"queuedMs"`
	DurationMs     int64   `json:"durationMs"`
	SSLNotAfter    *string `json:"sslNotAfter,omitempty"`
	SSLIssuer      string  `json:"sslIssuer,omitempty"`
	SSLFingerprint string  `json:"sslFingerprint,omitempty"`
}

type resultsRequest struct {
	ProbeID string      `json:"probeId"`
	Results []jobResult `json:"results"`
}

type resultsResponse struct {
	Acked []string `json:"acked"`
}

type canaryResult struct {
	Name       string `json:"name"`
	OK         bool   `json:"ok"`
	ResponseMs *int   `json:"responseMs,omitempty"`
	ErrorCode  string `json:"errorCode,omitempty"`
	Error      string `json:"error,omitempty"`
	CheckedAt  string `json:"checkedAt"`
}

const (
	pollTimeout       = 35 * time.Second
	maxPollBytes      = 1 << 20
	maxResultsPerPost = 50
	canaryEvery       = time.Minute
	selfAddrsEvery    = 5 * time.Minute
	resultGrace       = 2 * time.Minute
	maxPostsInFlight  = 4
	postTimeout       = 10 * time.Second
	selfRetry         = 10 * time.Second
)

// Tunable in tests.
var (
	errorBackoffMin = time.Second
	errorBackoffMax = 30 * time.Second
	authBackoff     = time.Minute
	resultRetryMin  = time.Second
	resultRetryMax  = 15 * time.Second
)

type canary struct {
	name string
	spec checks.Spec
	// Ormo's own health endpoint: configured by the operator, so it's checked with the
	// agent policy (a local-dev ORMO_URL is loopback) rather than the job policy.
	trusted bool
}

// canaries are TCP 443 to two public resolvers and HTTPS to Ormo's own /healthz (which
// also exercises TLS verification, and so the clock). Without a base URL (selftest
// with no ORMO_URL) the Ormo canary is skipped.
func canaries(baseURL string) []canary {
	list := []canary{
		{name: "tcp-1.1.1.1", spec: checks.Spec{Kind: checks.KindTCP, Target: "1.1.1.1:443", Timeout: 5 * time.Second}},
		{name: "tcp-8.8.8.8", spec: checks.Spec{Kind: checks.KindTCP, Target: "8.8.8.8:443", Timeout: 5 * time.Second}},
	}
	if baseURL != "" {
		list = append(list, canary{name: "https-ormo", spec: checks.Spec{Kind: checks.KindHTTP, Target: baseURL + "/healthz", Timeout: 10 * time.Second}, trusted: true})
	}
	return list
}

type httpStatusError struct{ status int }

func (e *httpStatusError) Error() string { return fmt.Sprintf("HTTP %d", e.status) }

type probe struct {
	cfg    config
	client *http.Client
	// Builds the job runner for the probe's own addresses, and lists them; tests swap both.
	newRunner func(self []netip.Addr) *checks.Runner
	selfAddrs func() ([]netip.Addr, error)
	runner    atomic.Pointer[checks.Runner]
	sem       chan struct{}
	// Jobs received and not yet handed to the sender, waiting for a slot included.
	inflight atomic.Int32
	lastRtt  atomic.Int64
	canaries atomic.Pointer[[]canaryResult]
	results  chan jobResult
	jobs     sync.WaitGroup
}

func externalRunner(self []netip.Addr) *checks.Runner {
	return &checks.Runner{Policy: checks.ExternalPolicy(self), UserAgent: checks.ExternalUserAgent}
}

var trustedRunner = &checks.Runner{Policy: checks.AgentPolicy(), UserAgent: "ormo-probe/" + version}

func newProbe(cfg config) *probe {
	p := &probe{
		cfg:       cfg,
		client:    &http.Client{Timeout: pollTimeout},
		newRunner: externalRunner,
		selfAddrs: checks.SelfAddrs,
		sem:       make(chan struct{}, cfg.concurrency),
		results:   make(chan jobResult, cfg.concurrency),
	}
	p.lastRtt.Store(-1)
	return p
}

// refreshSelf rebuilds the job runner for the host's current addresses. A failed or
// empty listing keeps the previous runner.
func (p *probe) refreshSelf() bool {
	self, err := p.selfAddrs()
	if err != nil || len(self) == 0 {
		log.Printf("couldn't list this host's addresses (%v); keeping the previous list", err)
		return false
	}
	p.runner.Store(p.newRunner(self))
	return true
}

// Run polls until ctx ends, then gives in-flight results a few seconds to go out. It
// takes no jobs until it knows its own addresses, which jobs must never reach.
func (p *probe) Run(ctx context.Context) {
	for !p.refreshSelf() {
		log.Printf("not taking jobs until this host's addresses can be listed (systemd units need AF_NETLINK)")
		if !sleepCtx(ctx, selfRetry) {
			return
		}
	}
	sendCtx, stopSending := context.WithCancel(context.Background())
	sent := make(chan struct{})
	go func() { p.sendResults(sendCtx); close(sent) }()
	go p.background(ctx)

	p.pollLoop(ctx)

	deadline := time.AfterFunc(5*time.Second, stopSending)
	defer deadline.Stop()
	p.jobs.Wait()
	close(p.results)
	<-sent
	stopSending()
}

func (p *probe) background(ctx context.Context) {
	canary := time.NewTicker(canaryEvery)
	self := time.NewTicker(selfAddrsEvery)
	defer canary.Stop()
	defer self.Stop()
	p.runCanaries(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-canary.C:
			p.runCanaries(ctx)
		case <-self.C:
			p.refreshSelf()
		}
	}
}

func (p *probe) runCanaries(ctx context.Context) {
	out := runCanaries(ctx, p.runner.Load(), canaries(p.cfg.baseURL))
	p.canaries.Store(&out)
	for _, c := range out {
		if !c.OK {
			log.Printf("canary %s failed: %s", c.Name, c.Error)
		}
	}
}

func runCanaries(ctx context.Context, r *checks.Runner, list []canary) []canaryResult {
	out := make([]canaryResult, len(list))
	var wg sync.WaitGroup
	for i, c := range list {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runner := r
			if c.trusted {
				runner = trustedRunner
			}
			at := time.Now().UTC()
			o := runner.Run(ctx, c.spec)
			out[i] = canaryResult{Name: c.name, OK: o.OK, ResponseMs: o.ResponseMs, ErrorCode: o.ErrorCode, Error: o.Error, CheckedAt: at.Format(time.RFC3339Nano)}
		}()
	}
	wg.Wait()
	return out
}

func jitter(d time.Duration) time.Duration {
	return d/2 + time.Duration(mrand.Int64N(int64(d/2)+1))
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (p *probe) pollLoop(ctx context.Context) {
	backoff := errorBackoffMin
	for ctx.Err() == nil {
		resp, err := p.poll(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			var status *httpStatusError
			wait := backoff
			if errors.As(err, &status) && (status.status == http.StatusUnauthorized || status.status == http.StatusForbidden) {
				log.Printf("Ormo rejected this probe's token (%v); trying again in about %s", err, authBackoff)
				wait = authBackoff
			} else {
				log.Printf("poll failed: %v; retrying in about %s", err, backoff)
				backoff = min(backoff*2, errorBackoffMax)
			}
			if !sleepCtx(ctx, jitter(wait)) {
				return
			}
			continue
		}
		backoff = errorBackoffMin
		received := time.Now()
		for _, j := range resp.Jobs {
			p.dispatch(ctx, j, received)
		}
		if resp.RetryInMs > 0 {
			if !sleepCtx(ctx, time.Duration(min(resp.RetryInMs, 60_000))*time.Millisecond) {
				return
			}
		}
	}
}

func (p *probe) poll(ctx context.Context) (*pollResponse, error) {
	req := pollRequest{
		ProbeID:     p.cfg.probeID,
		Version:     version,
		SentAt:      time.Now().UTC().Format(time.RFC3339Nano),
		ClockSynced: clockSynced(),
		Running:     int(p.inflight.Load()),
		Capacity:    p.cfg.concurrency,
	}
	if rtt := p.lastRtt.Load(); rtt >= 0 {
		req.LastRttMs = &rtt
	}
	if c := p.canaries.Load(); c != nil {
		req.Canaries = *c
	}
	var resp pollResponse
	elapsed, err := p.post(ctx, "/v1/probe/poll", req, &resp, maxPollBytes)
	if err != nil {
		return nil, err
	}
	p.lastRtt.Store(max(elapsed.Milliseconds()-resp.HeldMs, 0))
	return &resp, nil
}

func (p *probe) post(ctx context.Context, path string, body, into any, limit int64) (time.Duration, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.baseURL+path, bytes.NewReader(raw))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.cfg.token)
	req.Header.Set("User-Agent", "ormo-probe/"+version)
	started := time.Now()
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return 0, &httpStatusError{status: resp.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	elapsed := time.Since(started)
	if err != nil {
		return 0, err
	}
	if int64(len(data)) > limit {
		return 0, fmt.Errorf("reply larger than %d bytes", limit)
	}
	if err := json.Unmarshal(data, into); err != nil {
		return 0, fmt.Errorf("unreadable reply: %w", err)
	}
	return elapsed, nil
}

func (p *probe) dispatch(ctx context.Context, j job, received time.Time) {
	deadline := received.Add(time.Duration(j.DeadlineInMs) * time.Millisecond)
	p.jobs.Add(1)
	p.inflight.Add(1)
	go func() {
		defer p.jobs.Done()
		defer p.inflight.Add(-1)
		res := jobResult{JobID: j.JobID, RoundID: j.RoundID, CheckID: j.CheckID, Generation: j.Generation, Attempt: j.Attempt}
		jobCtx, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		busy := func() {
			res.ErrorCode, res.Error = checks.ErrUnavailable, "Probe was too busy to run this in time"
			res.QueuedMs = time.Since(received).Milliseconds()
			p.handOff(ctx, res)
		}
		select {
		case p.sem <- struct{}{}:
		case <-jobCtx.Done():
			if ctx.Err() == nil {
				busy()
			}
			return
		}
		// The slot is held until the result is handed to the sender, so a stalled
		// sender shows up as a full probe rather than piling up finished jobs.
		defer func() { <-p.sem }()
		if jobCtx.Err() != nil {
			if ctx.Err() == nil {
				busy()
			}
			return
		}
		started := time.Now()
		out := p.runner.Load().Run(jobCtx, checks.Spec{
			Kind:             j.Spec.Kind,
			Target:           j.Spec.Target,
			Timeout:          time.Duration(j.TimeoutMs) * time.Millisecond,
			ExpectedStatuses: j.Spec.ExpectedStatuses,
			Keyword:          j.Spec.Keyword,
			KeywordMode:      j.Spec.KeywordMode,
			FollowRedirects:  j.Spec.FollowRedirects,
		})
		if ctx.Err() != nil {
			return
		}
		res.OK, res.ResponseMs, res.StatusCode, res.ErrorCode, res.Error = out.OK, out.ResponseMs, out.StatusCode, out.ErrorCode, out.Error
		res.QueuedMs = started.Sub(received).Milliseconds()
		res.DurationMs = time.Since(started).Milliseconds()
		if out.SSL != nil {
			na := out.SSL.NotAfter.UTC().Format(time.RFC3339)
			res.SSLNotAfter, res.SSLIssuer, res.SSLFingerprint = &na, out.SSL.Issuer, out.SSL.Fingerprint
		}
		p.handOff(ctx, res)
	}()
}

func (p *probe) handOff(ctx context.Context, res jobResult) {
	select {
	case p.results <- res:
	case <-ctx.Done():
	}
}

type outgoing struct {
	res      jobResult
	expires  time.Time
	nextTry  time.Time
	backoff  time.Duration
	inFlight bool
	// Sent at least once already.
	retry bool
}

type postOutcome struct {
	ids   []string
	acked map[string]bool
	err   error
	retry bool
}

type postSlots struct{ total, retries int }

// sendResults posts results as soon as they arrive, up to maxPostsInFlight posts at
// once, each bounded by postTimeout. A result that isn't acknowledged is retried with
// its own backoff (Ormo dedups by job id) until a couple of minutes have passed; fresh
// results never wait behind those retries.
func (p *probe) sendResults(ctx context.Context) {
	pending := map[string]*outgoing{}
	done := make(chan postOutcome, maxPostsInFlight)
	var slots postSlots
	open := true
	for open || len(pending) > 0 || slots.total > 0 {
		now := time.Now()
		p.startPosts(ctx, pending, &slots, done, now)
		posts := slots.total

		var wake <-chan time.Time
		var timer *time.Timer
		if next, ok := nextDue(pending); ok && posts < maxPostsInFlight {
			timer = time.NewTimer(max(time.Until(next), 0))
			wake = timer.C
		}
		var in <-chan jobResult
		if open {
			in = p.results
		}
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			if len(pending) > 0 {
				log.Printf("stopping with %d results not acknowledged", len(pending))
			}
			return
		case res, ok := <-in:
			if !ok {
				open = false
				break
			}
			now := time.Now()
			pending[res.JobID] = &outgoing{res: res, expires: now.Add(resultGrace), nextTry: now, backoff: resultRetryMin}
		case out := <-done:
			slots.total--
			if out.retry {
				slots.retries--
			}
			if out.err != nil {
				log.Printf("sending %d results failed: %v", len(out.ids), out.err)
			}
			for _, id := range out.ids {
				o, ok := pending[id]
				if !ok {
					continue
				}
				if out.acked[id] {
					delete(pending, id)
					continue
				}
				o.inFlight, o.retry = false, true
				o.nextTry = time.Now().Add(jitter(o.backoff))
				o.backoff = min(o.backoff*2, resultRetryMax)
			}
		case <-wake:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

func nextDue(pending map[string]*outgoing) (time.Time, bool) {
	var next time.Time
	found := false
	for _, o := range pending {
		if !o.inFlight && (!found || o.nextTry.Before(next)) {
			next, found = o.nextTry, true
		}
	}
	return next, found
}

// startPosts sends whatever is due in batches of up to 50: first sends before retries,
// and retries never take the last slot, so a fresh confirm always has one.
func (p *probe) startPosts(ctx context.Context, pending map[string]*outgoing, slots *postSlots, done chan<- postOutcome, now time.Time) {
	for id, o := range pending {
		if !o.inFlight && now.After(o.expires) {
			delete(pending, id)
			log.Printf("gave up sending the result of job %s", id)
		}
	}
	for _, retry := range []bool{false, true} {
		for slots.total < maxPostsInFlight && (!retry || slots.retries < maxPostsInFlight-1) {
			var due []*outgoing
			for _, o := range pending {
				if !o.inFlight && o.retry == retry && !o.nextTry.After(now) {
					due = append(due, o)
				}
			}
			if len(due) == 0 {
				break
			}
			sort.Slice(due, func(i, j int) bool { return due[i].nextTry.Before(due[j].nextTry) })
			if len(due) > maxResultsPerPost {
				due = due[:maxResultsPerPost]
			}
			batch := make([]jobResult, len(due))
			ids := make([]string, len(due))
			for i, o := range due {
				o.inFlight = true
				batch[i], ids[i] = o.res, o.res.JobID
			}
			slots.total++
			if retry {
				slots.retries++
			}
			go func() {
				postCtx, cancel := context.WithTimeout(ctx, postTimeout)
				defer cancel()
				var resp resultsResponse
				elapsed, err := p.post(postCtx, "/v1/probe/results", resultsRequest{ProbeID: p.cfg.probeID, Results: batch}, &resp, 64*1024)
				acked := map[string]bool{}
				if err == nil {
					p.lastRtt.Store(elapsed.Milliseconds())
					for _, id := range resp.Acked {
						acked[id] = true
					}
				}
				done <- postOutcome{ids: ids, acked: acked, err: err, retry: retry}
			}()
		}
	}
}
