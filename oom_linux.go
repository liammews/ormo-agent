//go:build linux

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

const kmsgStateFileName = "kmsg.json"

// kmsgState is how far through this boot's kernel log the agent has read.
type kmsgState struct {
	BootID string `json:"bootId"`
	Seq    uint64 `json:"seq"`
}

// OOMWatcher reports processes the kernel kills for running out of memory. It reads
// the kernel log where it can (root, and not in a locked-down container), which names
// the process; otherwise it watches the kernel's count of kills, which any user can
// read, and reports "a process".
//
// The kernel log is read through a raw file descriptor, never an *os.File: Go hands a
// character device to its poller, and a poller read waits for the next kernel message
// instead of returning EAGAIN at the end of the log, which hung 0.9.0 and 0.9.1 for
// good wherever /dev/kmsg is readable (root on a host).
type OOMWatcher struct {
	stateDir string
	bootID   string
	// The kernel log, non-blocking; -1 when it isn't being read.
	kmsg    int
	lastSeq uint64
	saved   time.Time
	// Fallback: the count at the last look.
	counter    uint64
	counterSet bool
}

func NewOOMWatcher(stateDir string) *OOMWatcher {
	w := &OOMWatcher{stateDir: stateDir, bootID: currentBootID(), kmsg: -1}
	fd, err := unix.Open("/dev/kmsg", unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return w
	}
	w.kmsg = fd
	prev, known := w.readState()
	switch {
	case !known:
		// First run: kills from before the agent was installed aren't news.
		if _, err := unix.Seek(fd, 0, unix.SEEK_END); err != nil {
			unix.Close(fd)
			w.kmsg = -1
		}
	case prev.BootID == w.bootID:
		w.lastSeq = prev.Seq // Same boot: carry on after the last record read.
	}
	// A new boot reads the whole log, so kills during start-up count.
	return w
}

func (w *OOMWatcher) readState() (kmsgState, bool) {
	data, err := os.ReadFile(filepath.Join(w.stateDir, kmsgStateFileName))
	if err != nil {
		return kmsgState{}, false
	}
	var s kmsgState
	return s, json.Unmarshal(data, &s) == nil
}

func (w *OOMWatcher) saveState(now time.Time) {
	if w.stateDir == "" {
		return
	}
	data, _ := json.Marshal(kmsgState{BootID: w.bootID, Seq: w.lastSeq})
	path := filepath.Join(w.stateDir, kmsgStateFileName)
	if os.WriteFile(path+".tmp", data, 0o600) == nil {
		_ = os.Rename(path+".tmp", path)
	}
	w.saved = now
}

// Poll returns the kills since the last call.
func (w *OOMWatcher) Poll(now time.Time) []MachineEvent {
	if w.kmsg >= 0 {
		return w.pollKmsg(now)
	}
	return w.pollCounter(now)
}

func (w *OOMWatcher) pollKmsg(now time.Time) []MachineEvent {
	var events []MachineEvent
	var mono unix.Timespec
	_ = unix.ClockGettime(unix.CLOCK_MONOTONIC, &mono)
	nowUs := uint64(mono.Nano() / 1000)
	buf := make([]byte, 8192)
	advanced := false
	for i := 0; i < 10000; i++ {
		n, err := unix.Read(w.kmsg, buf)
		if err == unix.EPIPE || err == unix.EINTR {
			continue // EPIPE: records we hadn't read were overwritten; read on.
		}
		if err != nil || n <= 0 {
			break // EAGAIN: nothing more for now.
		}
		rec, ok := parseKmsgRecord(string(buf[:n]))
		if !ok || rec.Seq <= w.lastSeq && w.lastSeq != 0 {
			continue
		}
		w.lastSeq = rec.Seq
		advanced = true
		pid, name, ok := parseOOMKill(rec.Message)
		if !ok {
			continue
		}
		at := now
		if rec.TimestampUs <= nowUs {
			at = now.Add(-time.Duration(nowUs-rec.TimestampUs) * time.Microsecond)
		}
		p := pid
		events = append(events, MachineEvent{
			ID:      fmt.Sprintf("oom-%s-%d", w.bootID, rec.Seq),
			Kind:    "oom_kill",
			At:      eventTime(at),
			Subject: name,
			PID:     &p,
		})
	}
	// Ormo ignores an event it already has, so the position needn't be saved often.
	if advanced && (len(events) > 0 || now.Sub(w.saved) > 10*time.Minute) {
		w.saveState(now)
	}
	return events
}

func (w *OOMWatcher) pollCounter(now time.Time) []MachineEvent {
	data, err := os.ReadFile("/proc/vmstat")
	if err != nil {
		return nil
	}
	count, ok := parseVMStatOOMKills(string(data))
	if !ok {
		return nil
	}
	if !w.counterSet || count < w.counter {
		w.counter, w.counterSet = count, true
		return nil
	}
	var events []MachineEvent
	for n := w.counter + 1; n <= count && len(events) < 10; n++ {
		events = append(events, MachineEvent{
			ID:   fmt.Sprintf("oomcount-%s-%d", w.bootID, n),
			Kind: "oom_kill",
			At:   eventTime(now),
		})
	}
	w.counter = count
	return events
}

// Close releases the kernel log and saves the position.
func (w *OOMWatcher) Close() {
	if w.kmsg >= 0 {
		w.saveState(time.Now())
		unix.Close(w.kmsg)
		w.kmsg = -1
	}
}
