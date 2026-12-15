package main

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// blockedOOM never returns from Poll, like the kernel log read in 0.9.0 and 0.9.1.
type blockedOOM struct{ release chan struct{} }

func (b blockedOOM) Poll(time.Time) []MachineEvent { <-b.release; return nil }
func (blockedOOM) Close()                          {}

// No event source can hold up the heartbeat or a stop.
func TestHungEventSourceDoesNotBlockHeartbeatOrStop(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	oldOOM, oldInteractive, oldStop := newOOMPoller, isInteractive, stopTimeout
	newOOMPoller = func(string) oomPoller { return blockedOOM{release} }
	isInteractive = func() bool { return false }
	stopTimeout = 3 * time.Second
	defer func() { newOOMPoller, isInteractive, stopTimeout = oldOOM, oldInteractive, oldStop }()

	var beats atomic.Int32
	delivered := make(chan struct{}, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		beats.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
		delivered <- struct{}{}
	}))
	defer srv.Close()

	stateDir := t.TempDir()
	p := &agentProgram{cfg: Config{
		Endpoint: srv.URL + "/v1/ingest",
		Token:    "test",
		DeviceID: "test-device",
		Interval: 5 * time.Second,
		StateDir: stateDir,
		NoChecks: true,
	}}
	if err := p.Start(nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-delivered:
	case <-time.After(20 * time.Second):
		_ = p.Stop(nil)
		t.Fatal("no heartbeat while an event source was hung")
	}
	deadline := time.Now().Add(2 * time.Second)
	for !markedSince(stateDir, deliveredFileName, AgentVersion, time.Now().Add(-time.Minute)) {
		if time.Now().After(deadline) {
			t.Fatal("the first heartbeat wasn't recorded for ormo-agent update")
		}
		time.Sleep(20 * time.Millisecond)
	}

	stopped := make(chan struct{})
	go func() { _ = p.Stop(nil); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(stopTimeout + 2*time.Second):
		t.Fatal("Stop didn't return")
	}
}
