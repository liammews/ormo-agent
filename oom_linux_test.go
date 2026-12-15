//go:build linux

package main

import (
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The kernel log, like a pipe, is pollable: read through an *os.File, Go waits for the
// next record instead of returning at the end of the log. That hung 0.9.0 and 0.9.1
// before their first heartbeat on every root Linux host.
func TestOOMWatcherPollReturnsAtEndOfLog(t *testing.T) {
	var fds [2]int
	if err := unix.Pipe2(fds[:], unix.O_NONBLOCK|unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fds[1])
	w := &OOMWatcher{stateDir: t.TempDir(), bootID: "boot", kmsg: fds[0]}
	defer w.Close()

	poll := func() []MachineEvent {
		t.Helper()
		got := make(chan []MachineEvent, 1)
		go func() { got <- w.Poll(time.Now()) }()
		select {
		case events := <-got:
			return events
		case <-time.After(2 * time.Second):
			t.Fatal("Poll blocked at the end of the kernel log")
			return nil
		}
	}

	if events := poll(); len(events) != 0 {
		t.Fatalf("empty log: %+v", events)
	}
	record := "6,42,1000,-;Out of memory: Killed process 4242 (java) total-vm:9000kB, anon-rss:800kB\n"
	if _, err := unix.Write(fds[1], []byte(record)); err != nil {
		t.Fatal(err)
	}
	events := poll()
	if len(events) != 1 || events[0].Subject != "java" || events[0].ID != "oom-boot-42" {
		t.Fatalf("events = %+v", events)
	}
	if events := poll(); len(events) != 0 {
		t.Fatalf("read again: %+v", events)
	}
}
