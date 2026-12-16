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
)

// Tunable in tests.
var (
	errorBackoffMin = time.Second
	errorBackoffMax = 30 * time.Second
	authBackoff     = time.Minute
	resultRetryMin  = time.Second
)

type canary struct {
	name string
	spec checks.Spec
}

// canaries are TCP 443 to two public resolvers and HTTPS to Ormo's own /healthz (which
// also exercises TLS verification, and so the clock). Without a base URL (selftest
// with no ORMO_URL) the HTTPS canary is skipped.
func canaries(baseURL string) []canary {
	list := []canary{
		{"tcp-1.1.1.1", checks.Spec{Kind: checks.KindTCP, Target: "1.1.1.1:443", Timeout: 5 * time.Second}},
		{"tcp-8.8.8.8", checks.Spec{Kind: checks.KindTCP, Target: "8.8.8.8:443", Timeout: 5 * time.Second}},
	}
	if baseURL != "" {
		list = append(list, canary{"https-ormo", checks.Spec{Kind: checks.KindHTTP, Target: baseURL + "/healthz", Timeout: 10 * time.Second}})
	}
	return list
}

type pendingResult struct {
	res     jobResult
	expires time.Time
}

type httpStatusError struct{ status int }

func (e *httpStatusError) Error() string { return fmt.Sprintf("HTTP %d", e.status) }

type probe struct {
	cfg    config
	client *http.Client
	// Builds the runner for the probe's current addresses; tests swap it.
	newRunner func(self []netip.Addr) *checks.Runner
	runner    atomic.Pointer[checks.Runner]
	sem       chan struct{}
	running   atomic.Int32
	lastRtt   atomic.Int64
	canaries  atomic.Pointer[[]canaryResult]
	results   chan jobResult
	jobs      sync.WaitGroup
}

func externalRunner(self []netip.Addr) *checks.Runner {
	return &checks.Runner{Policy: checks.ExternalPolicy(self), UserAgent: checks.ExternalUserAgent}
}

func newProbe(cfg config) *probe {
	p := &probe{
		cfg:       cfg,
		client:    &http.Client{Timeout: pollTimeout},
		newRunner: externalRunner,
		sem:       make(chan struct{}, cfg.concurrency),
		results:   make(chan jobResult, 4*cfg.concurrency),
	}
	p.lastRtt.Store(-1)
	return p
}

func (p *probe) refreshSelf() {
	self, err := checks.SelfAddrs()
	if err != nil {
		log.Printf("couldn't list this host's addresses (%v); they aren't excluded from checks", err)
	}
	p.runner.Store(p.newRunner(self))
}

// Run polls until ctx ends, then gives in-flight results a few seconds to go out.
func (p *probe) Run(ctx context.Context) {
	p.refreshSelf()
	sendCtx, stopSending := context.WithCancel(context.Background())
	sent := make(chan struct{})
	go func() { p.sendResults(sendCtx); close(sent) }()
	go p.background(ctx)

	p.pollLoop(ctx)

	p.jobs.Wait()
	go func() {
		time.Sleep(5 * time.Second)
		stopSending()
	}()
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
			at := time.Now().UTC()
			o := r.Run(ctx, c.spec)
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
		Running:     int(p.running.Load()),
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
	go func() {
		defer p.jobs.Done()
		res := jobResult{JobID: j.JobID, RoundID: j.RoundID, CheckID: j.CheckID, Generation: j.Generation, Attempt: j.Attempt}
		jobCtx, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		select {
		case p.sem <- struct{}{}:
		case <-jobCtx.Done():
			if ctx.Err() != nil {
				return
			}
			res.ErrorCode, res.Error = checks.ErrUnavailable, "Probe was too busy to run this in time"
			res.QueuedMs = time.Since(received).Milliseconds()
			p.results <- res
			return
		}
		if jobCtx.Err() != nil {
			<-p.sem
			if ctx.Err() != nil {
				return
			}
			res.ErrorCode, res.Error = checks.ErrUnavailable, "Probe was too busy to run this in time"
			res.QueuedMs = time.Since(received).Milliseconds()
			p.results <- res
			return
		}
		p.running.Add(1)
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
		p.running.Add(-1)
		<-p.sem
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
		p.results <- res
	}()
}

// sendResults posts results as they arrive. Unacknowledged ones are sent again (Ormo
// dedups by job id) until a couple of minutes past their deadline.
func (p *probe) sendResults(ctx context.Context) {
	pending := map[string]pendingResult{}
	var order []string
	retryAt := time.Time{}
	retryWait := resultRetryMin
	open := true
	for open || len(pending) > 0 {
		var timer <-chan time.Time
		var t *time.Timer
		if len(pending) > 0 {
			t = time.NewTimer(max(time.Until(retryAt), 0))
			timer = t.C
		}
		var in <-chan jobResult
		if open {
			in = p.results
		}
		select {
		case <-ctx.Done():
			if len(pending) > 0 {
				log.Printf("stopping with %d results not acknowledged", len(pending))
			}
			return
		case res, ok := <-in:
			if !ok {
				open = false
				continue
			}
			pending[res.JobID] = pendingResult{res: res, expires: time.Now().Add(resultGrace)}
			order = append(order, res.JobID)
			// Gather whatever else is ready, then send at once.
			for more := true; more && len(order) < maxResultsPerPost; {
				select {
				case r, ok := <-p.results:
					if !ok {
						open, more = false, false
						break
					}
					pending[r.JobID] = pendingResult{res: r, expires: time.Now().Add(resultGrace)}
					order = append(order, r.JobID)
				default:
					more = false
				}
			}
			retryAt = time.Time{}
		case <-timer:
		}
		if t != nil {
			t.Stop()
		}
		if len(pending) == 0 || time.Now().Before(retryAt) {
			continue
		}
		now := time.Now()
		batch := make([]jobResult, 0, maxResultsPerPost)
		kept := order[:0]
		for _, id := range order {
			pr, ok := pending[id]
			if !ok {
				continue
			}
			if now.After(pr.expires) {
				delete(pending, id)
				log.Printf("gave up sending the result of job %s", id)
				continue
			}
			kept = append(kept, id)
			if len(batch) < maxResultsPerPost {
				batch = append(batch, pr.res)
			}
		}
		order = kept
		if len(batch) == 0 {
			continue
		}
		var resp resultsResponse
		elapsed, err := p.post(ctx, "/v1/probe/results", resultsRequest{ProbeID: p.cfg.probeID, Results: batch}, &resp, 64*1024)
		if err != nil {
			log.Printf("sending %d results failed: %v", len(batch), err)
			retryAt = time.Now().Add(jitter(retryWait))
			retryWait = min(retryWait*2, 15*time.Second)
			continue
		}
		p.lastRtt.Store(elapsed.Milliseconds())
		for _, id := range resp.Acked {
			delete(pending, id)
		}
		retryWait = resultRetryMin
		retryAt = time.Time{}
		if len(pending) > 0 {
			// Some weren't acknowledged (or didn't fit): try those again shortly.
			retryAt = time.Now().Add(resultRetryMin)
		}
	}
}
