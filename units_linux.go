//go:build linux

package main

import (
	"context"
	"os"
	"os/exec"
	"time"
)

// UnitWatcher lists systemd units in the failed state. Machines without systemd (and
// containers, which can't see the host's) report nothing.
type UnitWatcher struct {
	available bool
	last      *[]string
	checkedAt time.Time
}

func NewUnitWatcher() *UnitWatcher {
	_, err := os.Stat("/run/systemd/system")
	_, lookErr := exec.LookPath("systemctl")
	return &UnitWatcher{available: err == nil && lookErr == nil}
}

// Failed returns the failed units, checked at most once a minute. nil = not known.
func (w *UnitWatcher) Failed(ctx context.Context, now time.Time) *[]string {
	if !w.available {
		return nil
	}
	if w.last != nil && now.Sub(w.checkedAt) < time.Minute {
		return w.last
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, "systemctl", "list-units", "--state=failed",
		"--plain", "--no-legend", "--no-pager", "--full").Output()
	if err != nil {
		// Keep the last answer for a while rather than reporting nothing, which would
		// read as "not reported".
		if w.last != nil && now.Sub(w.checkedAt) < 10*time.Minute {
			return w.last
		}
		return nil
	}
	units := parseFailedUnits(string(out))
	w.last = &units
	w.checkedAt = now
	return w.last
}
