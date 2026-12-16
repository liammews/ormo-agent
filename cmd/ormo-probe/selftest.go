package main

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/liammews/ormo-agent/internal/checks"
)

// selftest runs the canaries and a ping under the probe's own policy, for the install
// script's smoke test. It needs no token.
func selftest(ctx context.Context, out io.Writer, baseURL string) bool {
	ok := true
	self, err := checks.SelfAddrs()
	if err != nil || len(self) == 0 {
		fmt.Fprintf(out, "self-addresses    -        FAIL: couldn't list this host's addresses (%v); the probe won't take jobs\n", err)
		ok = false
	}
	r := externalRunner(self)
	report := func(name string, o checks.Outcome) {
		status := "ok"
		if !o.OK {
			status, ok = "FAIL "+o.ErrorCode+": "+o.Error, false
		}
		latency := "-"
		if o.ResponseMs != nil {
			latency = fmt.Sprintf("%dms", *o.ResponseMs)
		}
		fmt.Fprintf(out, "%-16s %-8s %s\n", name, latency, status)
	}
	if baseURL == "" {
		fmt.Fprintln(out, "note: ORMO_URL isn't set, so the HTTPS canary is skipped")
	}
	for _, c := range runCanaries(ctx, r, canaries(baseURL)) {
		o := checks.Outcome{OK: c.OK, ResponseMs: c.ResponseMs, ErrorCode: c.ErrorCode, Error: c.Error}
		report(c.Name, o)
	}
	report("ping-1.1.1.1", r.Run(ctx, checks.Spec{Kind: checks.KindPing, Target: "1.1.1.1", Timeout: 5 * time.Second}))
	if synced := clockSynced(); synced != nil && !*synced {
		fmt.Fprintln(out, "clock            -        FAIL: NTP reports the clock unsynchronised")
		ok = false
	}
	return ok
}
