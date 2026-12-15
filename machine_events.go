package main

import (
	"context"
	"sync"
	"time"
)

// How often the event sources are read. Each one is cheap: the kernel log is read to
// its end, Docker answers for a window that has already ended, and systemd is asked
// at most once a minute.
const eventPollInterval = 5 * time.Second

// oomPoller is the out-of-memory watcher, swapped in tests.
type oomPoller interface {
	Poll(now time.Time) []MachineEvent
	Close()
}

var newOOMPoller = func(stateDir string) oomPoller { return NewOOMWatcher(stateDir) }

// machineEvents reads the machine-event sources (the kernel log, Docker's event log,
// systemd's failed units) on a goroutine of its own. A heartbeat only takes what it
// has gathered, so a source that hangs costs its events, never a heartbeat or a stop.
type machineEvents struct {
	queue  *EventQueue
	oom    oomPoller // nil when not watching
	deaths func(ctx context.Context, now time.Time) []MachineEvent
	failed func(ctx context.Context, now time.Time) *[]string

	mu        sync.Mutex
	settings  CollectionSettings
	units     *[]string
	firstPoll chan struct{}
	firstOnce sync.Once
	done      chan struct{}
}

func newMachineEvents(queue *EventQueue, oom oomPoller,
	deaths func(context.Context, time.Time) []MachineEvent,
	failed func(context.Context, time.Time) *[]string) *machineEvents {
	return &machineEvents{
		queue:     queue,
		oom:       oom,
		deaths:    deaths,
		failed:    failed,
		settings:  defaultCollection,
		firstPoll: make(chan struct{}),
		done:      make(chan struct{}),
	}
}

// SetCollection passes on what the server asked to collect.
func (m *machineEvents) SetCollection(s CollectionSettings) {
	m.mu.Lock()
	m.settings = s
	m.mu.Unlock()
}

// FailedUnits is the last answer from systemd; nil when not known.
func (m *machineEvents) FailedUnits() *[]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.units
}

// WaitFirstPoll waits up to max for the first read of every source, so the first
// heartbeat carries what happened while the agent was down.
func (m *machineEvents) WaitFirstPoll(ctx context.Context, max time.Duration) {
	t := time.NewTimer(max)
	defer t.Stop()
	select {
	case <-m.firstPoll:
	case <-t.C:
	case <-ctx.Done():
	}
}

// Done is closed once Run has returned.
func (m *machineEvents) Done() <-chan struct{} { return m.done }

// Run reads the sources until ctx ends.
func (m *machineEvents) Run(ctx context.Context) {
	defer close(m.done)
	if m.oom != nil {
		defer m.oom.Close()
	}
	ticker := time.NewTicker(eventPollInterval)
	defer ticker.Stop()
	for {
		m.poll(ctx, time.Now())
		m.firstOnce.Do(func() { close(m.firstPoll) })
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (m *machineEvents) poll(ctx context.Context, now time.Time) {
	m.mu.Lock()
	settings := m.settings
	m.mu.Unlock()
	if !settings.EventsOn() {
		m.queue.Clear()
		m.mu.Lock()
		m.units = nil
		m.mu.Unlock()
		return
	}
	if m.oom != nil {
		m.queue.Add(m.oom.Poll(now)...)
	}
	if settings.Containers && m.deaths != nil {
		m.queue.Add(m.deaths(ctx, now)...)
	}
	if m.failed != nil {
		units := m.failed(ctx, now)
		m.mu.Lock()
		m.units = units
		m.mu.Unlock()
	}
}
