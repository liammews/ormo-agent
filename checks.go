package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log"
	mrand "math/rand/v2"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/liammews/ormo-agent/internal/checks"
)

const (
	checkProtocol          = 2
	maxAssignedChecks      = 100
	maxResultsPerHeartbeat = 50
	maxQueuedPerCheck      = 20
	maxQueuedResults       = 1000
	maxCheckLease          = time.Hour
	minCheckInterval       = 30 * time.Second
	maxCheckInterval       = 24 * time.Hour
	maxFirstRunDelay       = time.Minute
	maxDeliveryBackoff     = 5 * time.Minute
	maxRetryAfter          = time.Hour
)

// How long after a failure the one local re-check runs; tests shorten it.
var recheckDelay = 2 * time.Second

// firstCheckDelay spreads newly assigned checks over their first interval (at most a
// minute), so 50 checks don't all start at once; tests zero it.
var firstCheckDelay = func(interval time.Duration) time.Duration {
	return time.Duration(mrand.Int64N(int64(min(interval, maxFirstRunDelay))))
}

type checkExecutor func(ctx context.Context, spec checks.Spec) checks.Outcome

type runningCheck struct {
	spec   AssignedCheck
	cancel context.CancelFunc
}

type resultQueue struct {
	results []CheckResult
	dropped int
}

// CheckRunner runs the checks Ormo assigns, for as long as their lease lasts. Results
// queue per check and ride the next heartbeats.
type CheckRunner struct {
	run    checkExecutor
	parent context.Context
	nonce  string
	seq    atomic.Uint64
	now    func() time.Time

	mu       sync.Mutex
	active   map[string]runningCheck
	leaseGen uint64
	lease    *time.Timer
	// The lease's end by the wall clock. The timer runs on the monotonic clock, which
	// stops while a machine sleeps; this catches a lease that ended during sleep.
	leaseEnd time.Time
	queues   map[string]*resultQueue
	queued   int
	// Results wait until then after failed deliveries.
	holdUntil time.Time
	failures  int
	wg        sync.WaitGroup
}

func NewCheckRunner(parent context.Context) *CheckRunner {
	runner := &checks.Runner{Policy: checks.AgentPolicy(), UserAgent: "ormo-agent/" + AgentVersion}
	r := newCheckRunner(parent, runner.Run)
	// Every connection, redirects included, checks the lease by the wall clock, so a
	// request in flight when the machine slept doesn't carry on past it.
	runner.BeforeDial = func() error {
		if !r.leaseHolds() {
			return errLeaseEnded
		}
		return nil
	}
	return r
}

var errLeaseEnded = errors.New("check lease ended")

func newCheckRunner(parent context.Context, run checkExecutor) *CheckRunner {
	return &CheckRunner{
		run:    run,
		parent: parent,
		nonce:  newBootNonce(),
		now:    time.Now,
		active: make(map[string]runningCheck),
		queues: make(map[string]*resultQueue),
	}
}

func newBootNonce() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// checkLease is how long an assignment holds, measured against the server's own clock
// when the reply says what it is, so a skewed local clock can't stretch it.
func checkLease(a *CheckAssignment, serverTime, localNow time.Time) time.Duration {
	until, err := time.Parse(time.RFC3339Nano, a.LeaseUntil)
	if err != nil {
		return 0
	}
	base := serverTime
	if base.IsZero() {
		base = localNow
	}
	d := until.Sub(base)
	if d < 0 {
		return 0
	}
	return min(d, maxCheckLease)
}

func toSpec(c AssignedCheck) (checks.Spec, bool) {
	if c.ID == "" || len(c.ID) > 128 {
		return checks.Spec{}, false
	}
	switch c.Kind {
	case checks.KindHTTP, checks.KindTCP, checks.KindPing:
	default:
		return checks.Spec{}, false
	}
	statuses := c.ExpectedStatuses
	if len(statuses) > checks.MaxStatuses {
		statuses = statuses[:checks.MaxStatuses]
	}
	keyword := c.Keyword
	if len(keyword) > checks.MaxKeywordLen {
		return checks.Spec{}, false
	}
	mode := checks.KeywordPresent
	if c.KeywordMode == checks.KeywordAbsent {
		mode = checks.KeywordAbsent
	}
	return checks.Spec{
		Kind:             c.Kind,
		Target:           c.Target,
		Timeout:          time.Duration(c.TimeoutMs) * time.Millisecond,
		ExpectedStatuses: statuses,
		Keyword:          keyword,
		KeywordMode:      mode,
		FollowRedirects:  c.FollowRedirects,
	}, true
}

func checkInterval(c AssignedCheck) time.Duration {
	d := time.Duration(c.IntervalSec) * time.Second
	return min(max(d, minCheckInterval), maxCheckInterval)
}

func equalAssignedCheck(a, b AssignedCheck) bool {
	if a.ID != b.ID || a.Generation != b.Generation || a.Kind != b.Kind || a.Target != b.Target ||
		a.IntervalSec != b.IntervalSec || a.TimeoutMs != b.TimeoutMs || a.Keyword != b.Keyword ||
		a.KeywordMode != b.KeywordMode || a.FollowRedirects != b.FollowRedirects ||
		len(a.ExpectedStatuses) != len(b.ExpectedStatuses) {
		return false
	}
	for i := range a.ExpectedStatuses {
		if a.ExpectedStatuses[i] != b.ExpectedStatuses[i] {
			return false
		}
	}
	return true
}

// Apply runs the assignment for lease. A check whose generation or spec changed
// restarts; one no longer assigned stops. A zero lease stops everything.
func (r *CheckRunner) Apply(a *CheckAssignment, lease time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if lease <= 0 {
		r.stopAllLocked("the check assignment's lease has already ended")
		return
	}

	desired := make(map[string]AssignedCheck, len(a.Checks))
	specs := make(map[string]checks.Spec, len(a.Checks))
	skipped := 0
	for i, c := range a.Checks {
		if i >= maxAssignedChecks {
			skipped += len(a.Checks) - i
			break
		}
		spec, ok := toSpec(c)
		if !ok {
			skipped++
			continue
		}
		desired[c.ID], specs[c.ID] = c, spec
	}
	if skipped > 0 {
		log.Printf("checks: skipped %d assigned checks this agent can't run", skipped)
	}

	changed := false
	for id, cur := range r.active {
		next, keep := desired[id]
		if !keep || !equalAssignedCheck(cur.spec, next) {
			cur.cancel()
			delete(r.active, id)
			changed = true
		}
	}
	for id, c := range desired {
		if _, running := r.active[id]; running {
			continue
		}
		ctx, cancel := context.WithCancel(r.parent)
		r.active[id] = runningCheck{spec: c, cancel: cancel}
		changed = true
		r.wg.Add(1)
		go func(c AssignedCheck, spec checks.Spec) {
			defer r.wg.Done()
			r.loop(ctx, c, spec)
		}(c, specs[id])
	}
	if changed {
		log.Printf("checks: running %d assigned checks", len(r.active))
	}

	r.leaseGen++
	gen := r.leaseGen
	if r.lease != nil {
		r.lease.Stop()
	}
	r.lease = time.AfterFunc(lease, func() { r.expire(gen) })
	r.leaseEnd = r.now().Round(0).Add(lease)
}

func (r *CheckRunner) expire(gen uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if gen != r.leaseGen {
		return
	}
	r.stopAllLocked("the check assignment's lease ran out without renewal")
}

// leaseHolds reports whether the lease is still current by the wall clock, and stops
// everything if it isn't.
func (r *CheckRunner) leaseHolds() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.now().Round(0).Before(r.leaseEnd) {
		return true
	}
	r.stopAllLocked("the check assignment's lease ran out (the machine may have been asleep)")
	return false
}

func (r *CheckRunner) stopAllLocked(reason string) {
	r.leaseGen++
	r.leaseEnd = time.Time{}
	if r.lease != nil {
		r.lease.Stop()
		r.lease = nil
	}
	if len(r.active) == 0 {
		return
	}
	for id, cur := range r.active {
		cur.cancel()
		delete(r.active, id)
	}
	log.Printf("checks: stopped all checks: %s", reason)
}

// Revoke stops every check and forgets queued results: Ormo no longer accepts this
// machine's token, so it may have been deleted or revoked.
func (r *CheckRunner) Revoke() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopAllLocked("Ormo rejected this machine's token")
	r.queues = make(map[string]*resultQueue)
	r.queued = 0
}

// Running is the number of checks running now.
func (r *CheckRunner) Running() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.active)
}

// Stop ends every check and waits for them to finish.
func (r *CheckRunner) Stop() {
	r.mu.Lock()
	r.stopAllLocked("the agent is stopping")
	r.mu.Unlock()
	r.wg.Wait()
}

func (r *CheckRunner) loop(ctx context.Context, c AssignedCheck, spec checks.Spec) {
	interval := checkInterval(c)
	wait := time.NewTimer(firstCheckDelay(interval))
	defer wait.Stop()
	select {
	case <-ctx.Done():
		return
	case <-wait.C:
	}
	r.runOnce(ctx, c, spec)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.runOnce(ctx, c, spec)
		}
	}
}

func recheckable(code string) bool {
	return code != checks.ErrBlocked && code != checks.ErrUnavailable
}

// runOnce is one run: an attempt and, if it failed, one re-check 2 seconds later. A
// run cut short (lease over, check changed, agent stopping) reports nothing.
func (r *CheckRunner) runOnce(ctx context.Context, c AssignedCheck, spec checks.Spec) {
	if !r.leaseHolds() {
		return
	}
	seq := r.seq.Add(1)
	at := r.now()
	out := r.run(ctx, spec)
	retried := false
	if !out.OK && recheckable(out.ErrorCode) && ctx.Err() == nil {
		t := time.NewTimer(recheckDelay)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		if !r.leaseHolds() {
			return
		}
		at = r.now()
		out = r.run(ctx, spec)
		retried = true
	}
	res := CheckResult{
		ID:         c.ID,
		Generation: c.Generation,
		BootNonce:  r.nonce,
		RunSeq:     seq,
		CheckedAt:  at.UTC().Format("2006-01-02T15:04:05.000Z07:00"),
		OK:         out.OK,
		Retried:    retried,
		ResponseMs: out.ResponseMs,
		StatusCode: out.StatusCode,
		ErrorCode:  out.ErrorCode,
		Error:      out.Error,
	}
	if out.SSL != nil {
		na := out.SSL.NotAfter.UTC().Format(time.RFC3339)
		res.SSLNotAfter, res.SSLIssuer, res.SSLFingerprint = &na, out.SSL.Issuer, out.SSL.Fingerprint
	}
	r.push(ctx, res)
}

// push queues a result unless its run was cancelled. The check is under the lock
// Revoke and expiry cancel under, so a result can't slip in after a 401 cleared the queue.
func (r *CheckRunner) push(ctx context.Context, res CheckResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	if !r.now().Round(0).Before(r.leaseEnd) {
		r.stopAllLocked("the check assignment's lease ran out (the machine may have been asleep)")
		return
	}
	r.addLocked(res)
}

func (r *CheckRunner) addLocked(res CheckResult) {
	q := r.queues[res.ID]
	if q == nil {
		q = &resultQueue{}
		r.queues[res.ID] = q
	}
	q.results = append(q.results, res)
	r.queued++
	if len(q.results) > 1 && q.results[len(q.results)-2].RunSeq > res.RunSeq {
		sort.Slice(q.results, func(i, j int) bool { return q.results[i].RunSeq < q.results[j].RunSeq })
	}
	for len(q.results) > maxQueuedPerCheck {
		r.dropOldestLocked(q)
	}
	for r.queued > maxQueuedResults {
		var oldest *resultQueue
		for _, cand := range r.queues {
			if len(cand.results) > 0 && (oldest == nil || cand.results[0].RunSeq < oldest.results[0].RunSeq) {
				oldest = cand
			}
		}
		r.dropOldestLocked(oldest)
	}
}

func (r *CheckRunner) dropOldestLocked(q *resultQueue) {
	q.dropped += 1 + q.results[0].Dropped
	q.results = q.results[1:]
	r.queued--
}

// Take removes up to limit queued results, oldest first, unless deliveries are
// backing off. Each check's first result carries how many of its results were dropped.
func (r *CheckRunner) Take(limit int) []CheckResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.queued == 0 || r.now().Before(r.holdUntil) {
		return nil
	}
	all := make([]CheckResult, 0, r.queued)
	for _, q := range r.queues {
		all = append(all, q.results...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].RunSeq < all[j].RunSeq })
	if limit > 0 && len(all) > limit {
		all = all[:limit]
	}
	taken := make(map[string]int)
	for i := range all {
		id := all[i].ID
		q := r.queues[id]
		if taken[id] == 0 {
			all[i].Dropped += q.dropped
			q.dropped = 0
		}
		taken[id]++
	}
	for id, n := range taken {
		q := r.queues[id]
		q.results = q.results[n:]
		r.queued -= n
		if len(q.results) == 0 && q.dropped == 0 {
			delete(r.queues, id)
		}
	}
	return all
}

// Return puts back results whose heartbeat didn't get through, and backs off: the
// next results wait min(5 s × 2^(failures-1), 5 min), or as long as Ormo's
// Retry-After asks (up to an hour) if that's longer.
func (r *CheckRunner) Return(results []CheckResult, retryAfter time.Duration) {
	if len(results) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, res := range results {
		r.addLocked(res)
	}
	r.failures++
	backoff := 5 * time.Second << min(r.failures-1, 10)
	backoff = max(min(backoff, maxDeliveryBackoff), min(retryAfter, maxRetryAfter))
	r.holdUntil = r.now().Add(backoff)
}

// Delivered ends any back-off; call it only when results went through.
func (r *CheckRunner) Delivered() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failures = 0
	r.holdUntil = time.Time{}
}
