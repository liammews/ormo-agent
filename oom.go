package main

import (
	"regexp"
	"strconv"
	"strings"
)

// The kernel's line when it kills a process for memory, system-wide or in a cgroup
// (a container's limit): "Out of memory: Killed process 1234 (java) total-vm:...".
// The name can hold spaces and brackets, so it runs to the last ") total-vm".
var (
	oomKilledFull  = regexp.MustCompile(`Killed process (\d+) \((.*)\) total-vm:`)
	oomKilledShort = regexp.MustCompile(`Killed process (\d+) \(([^)]*)\)`)
)

// parseOOMKill reads the pid and process name from a kernel log message.
func parseOOMKill(msg string) (pid int, name string, ok bool) {
	if !strings.Contains(msg, "Killed process") {
		return 0, "", false
	}
	m := oomKilledFull.FindStringSubmatch(msg)
	if m == nil {
		m = oomKilledShort.FindStringSubmatch(msg)
	}
	if m == nil {
		return 0, "", false
	}
	pid, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, "", false
	}
	return pid, m[2], true
}

// kmsgRecord is one /dev/kmsg record: "6,1234,5678901,-;message".
type kmsgRecord struct {
	Seq uint64
	// Microseconds since boot.
	TimestampUs uint64
	Message     string
}

func parseKmsgRecord(raw string) (kmsgRecord, bool) {
	head, msg, ok := strings.Cut(raw, ";")
	if !ok {
		return kmsgRecord{}, false
	}
	fields := strings.Split(head, ",")
	if len(fields) < 3 {
		return kmsgRecord{}, false
	}
	seq, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return kmsgRecord{}, false
	}
	ts, err := strconv.ParseUint(fields[2], 10, 64)
	if err != nil {
		return kmsgRecord{}, false
	}
	// Continuation lines (" SUBSYSTEM=...") follow the message after a newline.
	msg, _, _ = strings.Cut(msg, "\n")
	return kmsgRecord{Seq: seq, TimestampUs: ts, Message: msg}, true
}

// parseVMStatOOMKills reads the kernel's count of out-of-memory kills from /proc/vmstat.
func parseVMStatOOMKills(vmstat string) (uint64, bool) {
	for _, line := range strings.Split(vmstat, "\n") {
		name, value, ok := strings.Cut(strings.TrimSpace(line), " ")
		if ok && name == "oom_kill" {
			n, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}
