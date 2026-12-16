package checks

import (
	"context"
	"errors"
	"math"
	"net/netip"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

var pingTimeRe = regexp.MustCompile(`(?i)time[=<]\s*([0-9.]+)\s*ms`)

// PingCommand is the ping invocation for goos. The address is always numeric: the
// name was resolved and checked against the policy first.
func PingCommand(goos string, ip netip.Addr, timeout time.Duration) (string, []string) {
	secs := int(math.Ceil(timeout.Seconds()))
	if secs < 1 {
		secs = 1
	}
	msecs := strconv.Itoa(int(timeout.Milliseconds()))
	addr := ip.String()
	switch goos {
	case "windows":
		return "ping", []string{"-n", "1", "-w", msecs, addr}
	case "darwin":
		if ip.Is6() && !ip.Is4In6() {
			// macOS's ping is IPv4 only; ping6 has no reply timeout, so the context ends it.
			return "ping6", []string{"-c", "1", addr}
		}
		// macOS's -W is in milliseconds.
		return "ping", []string{"-c", "1", "-W", msecs, addr}
	default:
		return "ping", []string{"-c", "1", "-W", strconv.Itoa(secs), "--", addr}
	}
}

// ParsePingMs reads the round-trip time from ping's output.
func ParsePingMs(stdout string) (int, bool) {
	m := pingTimeRe.FindStringSubmatch(stdout)
	if len(m) == 2 {
		if f, err := strconv.ParseFloat(m[1], 64); err == nil && !math.IsNaN(f) && f >= 0 {
			return int(math.Round(f)), true
		}
	}
	return 0, false
}

func (r *Runner) runPing(ctx context.Context, spec Spec, timeout time.Duration) Outcome {
	host, err := ParsePingTarget(spec.Target)
	if err != nil {
		return fail(ErrOther, "Invalid target: "+err.Error())
	}
	addrs, err := r.resolve(ctx, host)
	if err != nil {
		return classify(err, ctx)
	}
	ip := addrs[0]
	goos := r.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	run := r.Exec
	if run == nil {
		run = defaultExec
	}
	name, args := PingCommand(goos, ip, timeout)
	started := time.Now()
	stdout, stderr, err := run(ctx, name, args...)
	elapsed := time.Since(started)

	combined := strings.ToLower(stdout + "\n" + stderr)
	replied := err == nil
	if goos == "windows" {
		// Windows ping exits 0 for "Destination host unreachable" replies from a router.
		// IPv4 replies carry TTL=; IPv6 replies ("Reply from ::1: time<1ms") only a time.
		_, timed := ParsePingMs(stdout)
		replied = err == nil && !strings.Contains(combined, "unreachable") &&
			(strings.Contains(combined, "ttl=") || timed)
	}
	if replied {
		if n, ok := ParsePingMs(stdout); ok {
			return Outcome{OK: true, ResponseMs: &n}
		}
		return Outcome{OK: true, ResponseMs: ms(elapsed)}
	}
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return fail(ErrUnavailable, "ping isn't installed on this machine")
	case strings.Contains(combined, "operation not permitted"), strings.Contains(combined, "permission denied"),
		strings.Contains(combined, "socket:"), strings.Contains(combined, "access denied"):
		return fail(ErrUnavailable, "ping isn't permitted on this machine")
	case ctx.Err() != nil:
		return fail(ErrTimeout, "No reply within the timeout")
	case strings.Contains(combined, "unreachable"):
		return fail(ErrUnreachable, "Host unreachable")
	default:
		return fail(ErrTimeout, "No reply")
	}
}
