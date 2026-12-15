package main

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestEventQueueKeepsOrderAndDropsDelivered(t *testing.T) {
	q := &EventQueue{}
	for i := 0; i < maxQueuedEvents+5; i++ {
		q.Add(MachineEvent{ID: fmt.Sprint(i), Kind: "oom_kill"})
	}
	if q.Len() != maxQueuedEvents {
		t.Fatalf("queue length %d, want %d", q.Len(), maxQueuedEvents)
	}
	batch := q.Peek(maxEventsPerHeartbeat)
	if len(batch) != maxEventsPerHeartbeat || batch[0].ID != "5" {
		t.Fatalf("first batch starts at %q with %d events", batch[0].ID, len(batch))
	}
	// Not delivered: the same batch goes again.
	if again := q.Peek(maxEventsPerHeartbeat); again[0].ID != "5" {
		t.Fatalf("resend starts at %q", again[0].ID)
	}
	q.Remove(batch)
	if q.Len() != maxQueuedEvents-maxEventsPerHeartbeat || q.Peek(1)[0].ID != "30" {
		t.Fatalf("after delivery: len %d, next %q", q.Len(), q.Peek(1)[0].ID)
	}
	q.Clear()
	if q.Peek(5) != nil {
		t.Fatal("cleared queue still has events")
	}
}

func TestRebootedSince(t *testing.T) {
	cases := []struct {
		name   string
		prev   bootState
		id     string
		uptime uint64
		want   bool
	}{
		{"same boot id", bootState{BootID: "a", UptimeSec: 500}, "a", 600, false},
		{"new boot id", bootState{BootID: "a", UptimeSec: 500}, "b", 600, true},
		// Windows: no id, so uptime going backwards means a restart.
		{"uptime grew", bootState{UptimeSec: 500}, "", 900, false},
		{"uptime reset", bootState{UptimeSec: 500}, "", 40, true},
	}
	for _, c := range cases {
		if got := rebootedSince(c.prev, c.id, c.uptime); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestBootTrackerTellsCrashFromCleanShutdown(t *testing.T) {
	if currentBootID() == "" && currentUptime() == 0 {
		t.Skip("no boot id or uptime here")
	}
	dir := t.TempDir()
	now := time.Now()

	// First run: nothing to compare with.
	if ev := NewBootTracker(dir).Start(now); ev != nil {
		t.Fatalf("first start reported %+v", ev)
	}
	// Agent restart in the same boot: no reboot.
	if ev := NewBootTracker(dir).Start(now); ev != nil {
		t.Fatalf("restart in the same boot reported %+v", ev)
	}

	// Pretend the last run was in another boot, and stopped cleanly.
	fake := bootState{BootID: "another-boot", UptimeSec: currentUptime() + 1_000_000, CleanStop: true}
	if err := writeBootState(dir, fake); err != nil {
		t.Fatal(err)
	}
	ev := NewBootTracker(dir).Start(now)
	if ev == nil || ev.Kind != "reboot" || ev.Clean == nil || !*ev.Clean {
		t.Fatalf("clean reboot: got %+v", ev)
	}

	// The same, with no clean-stop note: a crash.
	fake.CleanStop = false
	if err := writeBootState(dir, fake); err != nil {
		t.Fatal(err)
	}
	ev = NewBootTracker(dir).Start(now)
	if ev == nil || ev.Clean == nil || *ev.Clean {
		t.Fatalf("crash: got %+v", ev)
	}

	// A clean stop, then a start in the same boot, clears the note again.
	b := NewBootTracker(dir)
	b.Stopping()
	if s, _ := readBootState(dir); !s.CleanStop {
		t.Fatal("Stopping didn't save the note")
	}
	b.Start(now)
	if s, _ := readBootState(dir); s.CleanStop {
		t.Fatal("start didn't clear the note")
	}
}

func TestParseOOMKill(t *testing.T) {
	cases := []struct {
		msg  string
		pid  int
		name string
		ok   bool
	}{
		{"Out of memory: Killed process 4242 (java) total-vm:9000kB, anon-rss:800kB, file-rss:0kB, shmem-rss:0kB, UID:1000 pgtables:100kB oom_score_adj:0", 4242, "java", true},
		{"Memory cgroup out of memory: Killed process 77 (postgres) total-vm:1kB, anon-rss:1kB", 77, "postgres", true},
		{"Out of memory: Killed process 9 (Web Content (x)) total-vm:1kB", 9, "Web Content (x)", true},
		{"Killed process 12 (old-kernel), UID 0", 12, "old-kernel", true},
		{"usb 1-1: new high-speed USB device", 0, "", false},
	}
	for _, c := range cases {
		pid, name, ok := parseOOMKill(c.msg)
		if ok != c.ok || pid != c.pid || name != c.name {
			t.Errorf("%q: got (%d, %q, %v)", c.msg, pid, name, ok)
		}
	}
}

func TestParseKmsgRecord(t *testing.T) {
	rec, ok := parseKmsgRecord("3,1234,987654321,-;Out of memory: Killed process 1 (x) total-vm:1kB\n SUBSYSTEM=memory\n")
	if !ok || rec.Seq != 1234 || rec.TimestampUs != 987654321 || rec.Message != "Out of memory: Killed process 1 (x) total-vm:1kB" {
		t.Fatalf("got %+v, %v", rec, ok)
	}
	if _, ok := parseKmsgRecord("garbage"); ok {
		t.Fatal("parsed garbage")
	}
}

func TestParseVMStatOOMKills(t *testing.T) {
	n, ok := parseVMStatOOMKills("nr_free_pages 1\noom_kill 3\npgfault 9\n")
	if !ok || n != 3 {
		t.Fatalf("got %d, %v", n, ok)
	}
	if _, ok := parseVMStatOOMKills("nr_free_pages 1\n"); ok {
		t.Fatal("found a count that isn't there")
	}
}

func TestParseFailedUnits(t *testing.T) {
	out := "nginx.service loaded failed failed A high performance web server\n" +
		"● backup@daily.service loaded failed failed Backup\n" +
		"\n"
	got := parseFailedUnits(out)
	want := []string{"backup@daily.service", "nginx.service"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := parseFailedUnits(""); got == nil || len(got) != 0 {
		t.Fatalf("no failures should be an empty list, got %#v", got)
	}
}

func dockerEv(action, id string, at time.Time, attrs map[string]string) dockerEvent {
	var e dockerEvent
	e.Type = "container"
	e.Action = action
	e.Actor.ID = id
	e.Actor.Attributes = attrs
	e.TimeNano = at.UnixNano()
	return e
}

func TestDockerDeaths(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	s := newDockerEventState(start)
	at := func(sec int) time.Time { return start.Add(time.Duration(sec) * time.Second) }
	attrs := func(name, code string) map[string]string {
		return map[string]string{"name": name, "image": "repo/" + name + ":1", "exitCode": code, "traefik.secret": "x"}
	}

	got := s.deaths([]dockerEvent{
		// Crash, restarted by its policy.
		dockerEv("die", "aaaaaaaaaaaaaaaa", at(1), attrs("api", "1")),
		// Ran out of memory.
		dockerEv("oom", "bbbbbbbbbbbbbbbb", at(2), nil),
		dockerEv("die", "bbbbbbbbbbbbbbbb", at(2), attrs("plex", "137")),
		// docker stop: kill, then die. Not a crash, whatever the code.
		dockerEv("kill", "cccccccccccccccc", at(3), nil),
		dockerEv("die", "cccccccccccccccc", at(13), attrs("web", "137")),
		// Exited normally.
		dockerEv("die", "dddddddddddddddd", at(4), attrs("job", "0")),
	})
	if len(got) != 2 {
		t.Fatalf("got %d deaths: %+v", len(got), got)
	}
	if got[0].Subject != "api" || *got[0].ExitCode != 1 || got[0].OOMKilled {
		t.Errorf("crash: %+v", got[0])
	}
	if got[1].Subject != "plex" || !got[1].OOMKilled || got[1].Image != "repo/plex:1" {
		t.Errorf("oom: %+v", got[1])
	}
	// The next poll's window overlaps this one: nothing twice.
	again := s.deaths([]dockerEvent{dockerEv("die", "aaaaaaaaaaaaaaaa", at(1), attrs("api", "1"))})
	if len(again) != 0 {
		t.Fatalf("read an event twice: %+v", again)
	}
	// Labels never leave the machine.
	if data, _ := json.Marshal(got); strings.Contains(string(data), "traefik") {
		t.Fatalf("a label was sent: %s", data)
	}
}

func TestCollectionSettingsEventsDefaultOn(t *testing.T) {
	var old CollectionSettings
	_ = json.Unmarshal([]byte(`{"processes":true,"services":true,"containers":true,"packages":true}`), &old)
	if !old.EventsOn() {
		t.Fatal("an older Ormo that doesn't mention events should leave them on")
	}
	var off CollectionSettings
	_ = json.Unmarshal([]byte(`{"events":false}`), &off)
	if off.EventsOn() {
		t.Fatal("events:false should turn them off")
	}
}

func TestFailedUnitsAbsentVersusEmpty(t *testing.T) {
	without, _ := json.Marshal(HeartbeatPayload{})
	if strings.Contains(string(without), "failedUnits") {
		t.Fatalf("machines without systemd shouldn't send the field: %s", without)
	}
	empty := []string{}
	with, _ := json.Marshal(HeartbeatPayload{FailedUnits: &empty})
	if !strings.Contains(string(with), `"failedUnits":[]`) {
		t.Fatalf("no failures should send an empty list: %s", with)
	}
}
