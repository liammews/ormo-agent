package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// dockerEvent is one entry from Docker's GET /events. Attributes hold the container's
// labels too; only name, image and exitCode are ever read from them.
type dockerEvent struct {
	Type   string `json:"Type"`
	Action string `json:"Action"`
	Actor  struct {
		ID         string            `json:"ID"`
		Attributes map[string]string `json:"Attributes"`
	} `json:"Actor"`
	TimeNano int64 `json:"timeNano"`
}

// dockerEventState follows the event log between polls.
type dockerEventState struct {
	// Up to here has been read (nanoseconds since 1970).
	sinceNano int64
	// When each container was last stopped or killed through Docker, and ran out of
	// memory: a death straight after a `docker stop` is no crash.
	killedAt map[string]int64
	oomAt    map[string]int64
	// Events already read, by container, action and time: polls overlap at the edges,
	// and several events can share a timestamp.
	seen map[string]int64
}

func newDockerEventState(start time.Time) *dockerEventState {
	return &dockerEventState{
		sinceNano: start.UnixNano(),
		killedAt:  map[string]int64{},
		oomAt:     map[string]int64{},
		seen:      map[string]int64{},
	}
}

// Within this long before a death, a Docker kill or out-of-memory event explains it.
const dockerDeathWindow = int64(60 * time.Second)

// deaths turns a batch of Docker events into container_died events: crashes and
// out-of-memory kills, not containers stopped, restarted or removed on purpose.
func (s *dockerEventState) deaths(batch []dockerEvent) []MachineEvent {
	var out []MachineEvent
	for _, e := range batch {
		k := fmt.Sprintf("%s|%s|%d", e.Actor.ID, e.Action, e.TimeNano)
		if _, dup := s.seen[k]; dup {
			continue
		}
		s.seen[k] = e.TimeNano
		if e.TimeNano > s.sinceNano {
			s.sinceNano = e.TimeNano
		}
		if e.Type != "" && e.Type != "container" {
			continue
		}
		id := e.Actor.ID
		switch e.Action {
		case "kill":
			s.killedAt[id] = e.TimeNano
		case "oom":
			s.oomAt[id] = e.TimeNano
		case "die", "died": // Podman's native name is "died".
			oom := e.TimeNano-s.oomAt[id] < dockerDeathWindow
			killed := e.TimeNano-s.killedAt[id] < dockerDeathWindow
			delete(s.oomAt, id)
			delete(s.killedAt, id)
			code, err := strconv.Atoi(e.Actor.Attributes["exitCode"])
			if !oom && (killed || err != nil || code == 0) {
				continue
			}
			ev := MachineEvent{
				ID:        fmt.Sprintf("ctr-%s-%d", shortContainerID(id), e.TimeNano),
				Kind:      "container_died",
				At:        eventTime(time.Unix(0, e.TimeNano)),
				Subject:   strings.TrimPrefix(e.Actor.Attributes["name"], "/"),
				OOMKilled: oom,
				Image:     cleanDockerImage(e.Actor.Attributes["image"]),
			}
			if err == nil {
				c := code
				ev.ExitCode = &c
			}
			out = append(out, ev)
		}
	}
	// Forget kills and out-of-memory events too old to explain anything.
	for id, at := range s.killedAt {
		if s.sinceNano-at > dockerDeathWindow {
			delete(s.killedAt, id)
		}
	}
	for id, at := range s.oomAt {
		if s.sinceNano-at > dockerDeathWindow {
			delete(s.oomAt, id)
		}
	}
	for k, at := range s.seen {
		if s.sinceNano-at > dockerDeathWindow {
			delete(s.seen, k)
		}
	}
	return out
}

func shortContainerID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func nanoParam(n int64) string {
	return fmt.Sprintf("%d.%09d", n/int64(time.Second), n%int64(time.Second))
}

// ContainerDeaths reads Docker's event log since the last call: containers that
// crashed or ran out of memory.
func (d *DockerCollector) ContainerDeaths(ctx context.Context, now time.Time) []MachineEvent {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	if d.events == nil {
		d.events = newDockerEventState(now)
		d.mu.Unlock()
		return nil
	}
	state := d.events
	d.mu.Unlock()

	// A window that has already ended, so Docker answers at once instead of streaming.
	until := now.Add(-500 * time.Millisecond).UnixNano()
	if until <= state.sinceNano {
		return nil
	}
	filters, _ := json.Marshal(map[string][]string{
		"type":  {"container"},
		"event": {"die", "oom", "kill"},
	})
	q := url.Values{}
	q.Set("since", nanoParam(state.sinceNano))
	q.Set("until", nanoParam(until))
	q.Set("filters", string(filters))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.baseURL+"/events?"+q.Encode(), nil)
	if err != nil {
		return nil
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// An older socket proxy refuses /events; the compose file from Ormo allows it.
		return nil
	}
	var batch []dockerEvent
	dec := json.NewDecoder(io.LimitReader(resp.Body, 1<<20))
	for len(batch) < 1000 {
		var e dockerEvent
		if err := dec.Decode(&e); err != nil {
			break
		}
		batch = append(batch, e)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	out := state.deaths(batch)
	if state.sinceNano < until {
		state.sinceNano = until
	}
	return out
}
