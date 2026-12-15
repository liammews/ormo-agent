package main

import (
	"sync"
	"time"
)

// MachineEvent is something that happened on the machine, sent with the next heartbeat.
// Only short, parsed fields: never log lines or command lines.
type MachineEvent struct {
	// Unique per machine and stable across resends, so Ormo stores each event once.
	ID   string `json:"id"`
	Kind string `json:"kind"`
	At   string `json:"at"`
	// Process name (oom_kill) or container name (container_died).
	Subject string `json:"subject,omitempty"`
	// reboot: whether the previous boot shut down cleanly.
	Clean *bool `json:"clean,omitempty"`
	// oom_kill: the killed process.
	PID *int `json:"pid,omitempty"`
	// container_died.
	ExitCode  *int   `json:"exitCode,omitempty"`
	OOMKilled bool   `json:"oomKilled,omitempty"`
	Image     string `json:"image,omitempty"`
}

const (
	// Events kept while Ormo can't be reached; the oldest go first past this.
	maxQueuedEvents = 100
	// Events per heartbeat. A backlog goes out over several, keeping each one small.
	maxEventsPerHeartbeat = 25
)

func eventTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// EventQueue holds events until a heartbeat delivers them.
type EventQueue struct {
	mu     sync.Mutex
	events []MachineEvent
}

// Add queues events, dropping the oldest when full. A reboot stays first: it says
// why the machine was away, so it goes out with the first heartbeat.
func (q *EventQueue) Add(events ...MachineEvent) {
	if len(events) == 0 {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.events = append(q.events, events...)
	if over := len(q.events) - maxQueuedEvents; over > 0 {
		q.events = q.events[over:]
	}
}

// Peek returns up to n events to send, without removing them.
func (q *EventQueue) Peek(n int) []MachineEvent {
	q.mu.Lock()
	defer q.mu.Unlock()
	if n > len(q.events) {
		n = len(q.events)
	}
	if n == 0 {
		return nil
	}
	return append([]MachineEvent(nil), q.events[:n]...)
}

// Remove drops events Ormo has received.
func (q *EventQueue) Remove(sent []MachineEvent) {
	if len(sent) == 0 {
		return
	}
	done := make(map[string]struct{}, len(sent))
	for _, e := range sent {
		done[e.ID] = struct{}{}
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	kept := q.events[:0]
	for _, e := range q.events {
		if _, ok := done[e.ID]; !ok {
			kept = append(kept, e)
		}
	}
	q.events = kept
}

// Clear drops everything, when events are turned off.
func (q *EventQueue) Clear() {
	q.mu.Lock()
	q.events = nil
	q.mu.Unlock()
}

// Len is the number of events waiting.
func (q *EventQueue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.events)
}
