//go:build !windows

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeAgent is a "binary" that answers --version like the real one.
func fakeAgent(version string) []byte {
	return []byte("#!/bin/sh\necho \"ormo-agent " + version + "\"\n")
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

type fakeServer struct {
	version string
	binary  []byte
	sha     string // defaults to the binary's
}

func (f fakeServer) start(t *testing.T) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/agent/release":
			sha := f.sha
			if sha == "" {
				sha = sum(f.binary)
			}
			_ = json.NewEncoder(w).Encode(releaseInfo{
				Version: f.version,
				Assets: map[string]releaseAsset{
					"ormo-agent-linux-amd64":       {URL: srv.URL + "/dl/ormo-agent-linux-amd64", SHA256: sha},
					"ormo-agent-windows-amd64.exe": {URL: srv.URL + "/dl/ormo-agent-linux-amd64", SHA256: sha},
				},
			})
		case "/dl/ormo-agent-linux-amd64":
			_, _ = w.Write(f.binary)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

type harness struct {
	u        updater
	exe      string
	out      *bytes.Buffer
	restarts int
}

func newHarness(t *testing.T, current string) *harness {
	t.Helper()
	dir := t.TempDir()
	exe := filepath.Join(dir, "ormo-agent")
	if err := os.WriteFile(exe, fakeAgent(current), 0o755); err != nil {
		t.Fatal(err)
	}
	h := &harness{exe: exe, out: &bytes.Buffer{}}
	h.u = updater{
		client:  http.DefaultClient,
		out:     h.out,
		exe:     exe,
		goos:    "linux",
		goarch:  "amd64",
		current: current,
		restart: func() error { h.restarts++; return nil },
		healthy: func(string, time.Time) bool { return true },
		wait:    50 * time.Millisecond,
	}
	return h
}

func (h *harness) installed(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(h.exe)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// leftovers lists files in the binary's folder other than the binary and its backup.
func (h *harness) leftovers(t *testing.T) []string {
	t.Helper()
	entries, _ := os.ReadDir(filepath.Dir(h.exe))
	var out []string
	for _, e := range entries {
		if e.Name() != "ormo-agent" && e.Name() != "ormo-agent.previous" {
			out = append(out, e.Name())
		}
	}
	return out
}

func TestUpdateInstallsNewerRelease(t *testing.T) {
	srv := fakeServer{version: "0.9.0", binary: fakeAgent("0.9.0")}.start(t)
	h := newHarness(t, "0.7.0")
	if err := h.u.run(srv.URL + "/v1/ingest"); err != nil {
		t.Fatal(err)
	}
	if got := h.installed(t); got != string(fakeAgent("0.9.0")) {
		t.Fatalf("installed %q", got)
	}
	prev, err := os.ReadFile(h.exe + ".previous")
	if err != nil || string(prev) != string(fakeAgent("0.7.0")) {
		t.Fatalf("backup = %q, %v", prev, err)
	}
	if h.restarts != 1 {
		t.Fatalf("restarts = %d", h.restarts)
	}
	if !strings.Contains(h.out.String(), "v0.7.0 → v0.9.0") {
		t.Fatalf("output: %s", h.out)
	}
	if l := h.leftovers(t); len(l) > 0 {
		t.Fatalf("left behind %v", l)
	}
}

func TestUpdateUpToDate(t *testing.T) {
	for _, current := range []string{"0.9.0", "1.0.0"} {
		srv := fakeServer{version: "0.9.0", binary: fakeAgent("0.9.0")}.start(t)
		h := newHarness(t, current)
		if err := h.u.run(srv.URL); err != nil {
			t.Fatal(err)
		}
		if h.installed(t) != string(fakeAgent(current)) || h.restarts != 0 {
			t.Fatalf("%s: changed something", current)
		}
		if !strings.Contains(h.out.String(), "up to date") {
			t.Fatalf("output: %s", h.out)
		}
	}
}

func TestUpdateRefusesBadDownloads(t *testing.T) {
	cases := map[string]fakeServer{
		"checksum mismatch": {version: "0.9.0", binary: fakeAgent("0.9.0"), sha: strings.Repeat("a", 64)},
		"invalid checksum":  {version: "0.9.0", binary: fakeAgent("0.9.0"), sha: "abc"},
		"wrong version":     {version: "0.9.0", binary: fakeAgent("0.8.0")},
		"doesn't run":       {version: "0.9.0", binary: []byte("\x7fELF not really")},
	}
	for name, server := range cases {
		t.Run(name, func(t *testing.T) {
			srv := server.start(t)
			h := newHarness(t, "0.7.0")
			if err := h.u.run(srv.URL); err == nil {
				t.Fatal("expected an error")
			}
			if h.installed(t) != string(fakeAgent("0.7.0")) || h.restarts != 0 {
				t.Fatal("changed the installed agent")
			}
			if l := h.leftovers(t); len(l) > 0 {
				t.Fatalf("left behind %v", l)
			}
		})
	}
}

func TestUpdateNoBuildForPlatform(t *testing.T) {
	srv := fakeServer{version: "0.9.0", binary: fakeAgent("0.9.0")}.start(t)
	h := newHarness(t, "0.7.0")
	h.u.goos = "darwin"
	err := h.u.run(srv.URL)
	if err == nil || !strings.Contains(err.Error(), "darwin/amd64") {
		t.Fatalf("err = %v", err)
	}
}

func TestUpdateRollsBack(t *testing.T) {
	for name, setup := range map[string]func(h *harness){
		"restart fails": func(h *harness) {
			h.u.restart = func() error {
				h.restarts++
				if h.restarts == 1 {
					return errors.New("boom")
				}
				return nil
			}
		},
		"new version never starts": func(h *harness) {
			h.u.healthy = func(version string, _ time.Time) bool { return version != "0.9.0" }
		},
		// 0.9.1 on a root Linux host: the service came up and said it started, then hung
		// before its first heartbeat. Starting isn't enough to keep it.
		"new version starts but never delivers a heartbeat": func(h *harness) {
			stateDir := t.TempDir()
			h.u.healthy = func(version string, since time.Time) bool {
				return markedSince(stateDir, deliveredFileName, version, since)
			}
			h.u.restart = func() error {
				h.restarts++
				markVersion(stateDir, startedFileName)
				return nil
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := fakeServer{version: "0.9.0", binary: fakeAgent("0.9.0")}.start(t)
			h := newHarness(t, "0.7.0")
			setup(h)
			err := h.u.run(srv.URL)
			if err == nil || !strings.Contains(err.Error(), "v0.7.0 is back in place") {
				t.Fatalf("err = %v", err)
			}
			if h.installed(t) != string(fakeAgent("0.7.0")) {
				t.Fatal("old version wasn't restored")
			}
			if h.restarts != 2 {
				t.Fatalf("restarts = %d", h.restarts)
			}
		})
	}
}

func TestUpdateWithoutService(t *testing.T) {
	srv := fakeServer{version: "0.9.0", binary: fakeAgent("0.9.0")}.start(t)
	h := newHarness(t, "0.7.0")
	h.u.restart = func() error { return errNoService }
	if err := h.u.run(srv.URL); err != nil {
		t.Fatal(err)
	}
	if h.installed(t) != string(fakeAgent("0.9.0")) {
		t.Fatal("not installed")
	}
	if !strings.Contains(h.out.String(), "restart the agent yourself") {
		t.Fatalf("output: %s", h.out)
	}
}

func TestUpdateReadOnlyFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write anywhere")
	}
	srv := fakeServer{version: "0.9.0", binary: fakeAgent("0.9.0")}.start(t)
	h := newHarness(t, "0.7.0")
	dir := filepath.Dir(h.exe)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	err := h.u.run(srv.URL)
	if err == nil || !strings.Contains(err.Error(), "with sudo") {
		t.Fatalf("err = %v", err)
	}
}

func TestVersionNewer(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"0.7.0", "0.6.3", true},
		{"0.10.0", "0.9.9", true},
		{"1.0.0", "0.99.99", true},
		{"0.6.3", "0.6.3", false},
		{"0.6.2", "0.6.3", false},
		{"v0.7.0", "0.6.3", true},
		{"0.7.0", "dev", true},
		{"garbage", "0.6.3", false},
		{"0.7", "0.6.3", false},
		{"0.7.0-rc1", "0.6.3", false},
		{"-1.0.0", "0.6.3", false},
	}
	for _, c := range cases {
		if got := versionNewer(c.a, c.b); got != c.want {
			t.Errorf("versionNewer(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

func TestReleaseURL(t *testing.T) {
	cases := map[string]string{
		"https://ormo.example/v1/ingest":      "https://ormo.example/v1/agent/release",
		"https://ormo.example/v1/ingest/":     "https://ormo.example/v1/agent/release",
		"https://ormo.example/sub/v1/ingest":  "https://ormo.example/sub/v1/agent/release",
		"http://localhost:4000/v1/ingest?x=1": "http://localhost:4000/v1/agent/release",
	}
	for in, want := range cases {
		if got, err := releaseURL(in); err != nil || got != want {
			t.Errorf("releaseURL(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := releaseURL("not a url"); err == nil {
		t.Error("expected an error")
	}
}

func TestSavedEndpoint(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if got := readSavedEndpoint(dir); got != "" {
		t.Fatalf("got %q", got)
	}
	saveEndpoint(dir, "https://a.example/v1/ingest")
	saveEndpoint(dir, "https://b.example/v1/ingest")
	if got := readSavedEndpoint(dir); got != "https://b.example/v1/ingest" {
		t.Fatalf("got %q", got)
	}
	info, err := os.Stat(filepath.Join(dir, endpointFileName))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, %v", info.Mode(), err)
	}

	// An explicit endpoint wins; otherwise the saved one.
	cfg := Config{StateDir: dir, Endpoint: "http://localhost:4000/v1/ingest"}
	if got, err := updateEndpoint(cfg); err != nil || got != "https://b.example/v1/ingest" {
		t.Fatalf("saved: %q, %v", got, err)
	}
	cfg.EndpointSet = true
	if got, _ := updateEndpoint(cfg); got != "http://localhost:4000/v1/ingest" {
		t.Fatalf("explicit: %q", got)
	}
	if _, err := updateEndpoint(Config{StateDir: t.TempDir()}); err == nil {
		t.Fatal("expected an error with nothing saved")
	}
}

func TestStartedMarker(t *testing.T) {
	for _, name := range []string{startedFileName, deliveredFileName} {
		dir := t.TempDir()
		before := time.Now()
		if markedSince(dir, name, AgentVersion, before) {
			t.Fatalf("%s: marked with no file", name)
		}
		if name == startedFileName {
			markStarted(dir)
		} else {
			markDelivered(dir)
		}
		if !markedSince(dir, name, AgentVersion, before) {
			t.Fatalf("%s: marker not seen", name)
		}
		if markedSince(dir, name, "9.9.9", before) {
			t.Fatalf("%s: wrong version accepted", name)
		}
		if markedSince(dir, name, AgentVersion, time.Now().Add(time.Minute)) {
			t.Fatalf("%s: an old marker counted", name)
		}
	}
}

// Windows: the .exe build, swapped by renaming the running binary aside.
func TestUpdateWindowsSwapsByRename(t *testing.T) {
	srv := fakeServer{version: "0.9.0", binary: fakeAgent("0.9.0")}.start(t)
	h := newHarness(t, "0.7.0")
	h.u.goos = "windows"
	if err := h.u.run(srv.URL); err != nil {
		t.Fatal(err)
	}
	if h.installed(t) != string(fakeAgent("0.9.0")) {
		t.Fatal("not installed")
	}
	if prev, err := os.ReadFile(h.exe + ".previous"); err != nil || string(prev) != string(fakeAgent("0.7.0")) {
		t.Fatalf("backup = %q, %v", prev, err)
	}
	if l := h.leftovers(t); len(l) > 0 {
		t.Fatalf("left behind %v", l)
	}

	// And back again when the new version doesn't start.
	h2 := newHarness(t, "0.7.0")
	h2.u.goos = "windows"
	h2.u.healthy = func(version string, _ time.Time) bool { return version != "0.9.0" }
	if err := h2.u.run(srv.URL); err == nil || !strings.Contains(err.Error(), "back in place") {
		t.Fatalf("err = %v", err)
	}
	if h2.installed(t) != string(fakeAgent("0.7.0")) {
		t.Fatal("old version wasn't restored")
	}
}

func TestWindowsSystemDrive(t *testing.T) {
	for in, want := range map[string]string{"C:": "C:", "d:": "D:", `E:\`: "E:", "": "C:", "nonsense": "C:"} {
		got := windowsSystemDrive(func(string) string { return in })
		if got != want {
			t.Errorf("windowsSystemDrive(%q) = %q, want %q", in, got, want)
		}
	}
}
