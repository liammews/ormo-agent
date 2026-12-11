package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestAlertsTableAndJSON(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/machines":
			fmt.Fprint(w, `{"machines":[{"id":"dev-nas","name":"NAS","hostname":"nas"}]}`)
		case "/api/v1/alerts":
			if got := r.URL.Query().Get("machine"); got == "dev-nas" {
				if r.URL.Query().Get("limit") != "5" {
					t.Errorf("expected limit=5, got %q", r.URL.Query().Get("limit"))
				}
				fmt.Fprint(w, `{"alerts":[{"id":"a1","deviceId":"dev-nas","machineName":"NAS","severity":"critical","message":"Disk over 90%","createdAt":"2026-12-11T20:00:00Z"}]}`)
				return
			}
			fmt.Fprint(w, `{"alerts":[{"id":"a1","deviceId":"dev-nas","machineName":"NAS","severity":"critical","message":"Disk over 90%","createdAt":"2026-12-11T20:00:00Z"},{"id":"a2","deviceId":"dev-vps","hostname":"vps","severity":"warning","message":"CPU high","createdAt":"2026-12-11T19:00:00Z"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("ORMO_API_URL", server.URL)
	t.Setenv("ORMO_API_KEY", "alert-key")

	var out bytes.Buffer
	if err := showAlerts(context.Background(), nil, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"SEVERITY", "critical", "NAS", "Disk over 90%", "warning", "vps", "CPU high"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in %q", want, out.String())
		}
	}

	var jsonOut bytes.Buffer
	if err := showAlerts(context.Background(), []string{"nas", "--limit", "5", "--json"}, &jsonOut); err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Alerts []alertItem `json:"alerts"`
	}
	if err := json.Unmarshal(jsonOut.Bytes(), &parsed); err != nil {
		t.Fatalf("invalid alerts json: %v", err)
	}
	if len(parsed.Alerts) != 1 || parsed.Alerts[0].ID != "a1" {
		t.Fatalf("unexpected filtered alerts: %+v", parsed)
	}
}

func TestContainersFleetAndSingleMachine(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/machines":
			fmt.Fprint(w, `{"machines":[{"id":"dev-nas","name":"NAS","hostname":"nas","status":"online","counts":{"containers":2}},{"id":"dev-mini","name":"Mac Mini","hostname":"mini","status":"online","counts":{"containers":0}}]}`)
		case "/api/v1/machines/dev-nas":
			fmt.Fprint(w, `{"id":"dev-nas","name":"NAS","hostname":"nas","status":"online","containers":[{"id":"c2","name":"frigate","image":"frigate:stable","state":"running","status":"Up 2 days","health":"healthy","cpuPct":14.2,"memUsedBytes":536870912,"netRxBps":10240,"netTxBps":2048},{"id":"c1","name":"caddy","image":"caddy:2","state":"running","status":"Up 2 days","health":"unhealthy","cpuPct":0.5,"memUsedBytes":33554432,"netRxBps":512,"netTxBps":512}]}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("ORMO_API_URL", server.URL)
	t.Setenv("ORMO_API_KEY", "ct-key")

	var out bytes.Buffer
	if err := showContainers(context.Background(), nil, &out); err != nil {
		t.Fatal(err)
	}
	// Sorted alphabetically: caddy before frigate.
	if strings.Index(out.String(), "caddy") > strings.Index(out.String(), "frigate") {
		t.Fatalf("expected containers sorted alphabetically: %s", out.String())
	}
	for _, want := range []string{"CONTAINER", "HOST", "NAS", "healthy", "unhealthy", "512.0 MiB"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in %q", want, out.String())
		}
	}

	var jsonOut bytes.Buffer
	if err := showContainers(context.Background(), []string{"nas", "--json"}, &jsonOut); err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Containers []containerEntry `json:"containers"`
	}
	if err := json.Unmarshal(jsonOut.Bytes(), &parsed); err != nil {
		t.Fatalf("invalid containers json: %v", err)
	}
	if len(parsed.Containers) != 2 || parsed.Containers[0].Name != "caddy" || parsed.Containers[0].MachineName != "NAS" {
		t.Fatalf("unexpected containers json: %+v", parsed)
	}
}

func TestWhoamiLogoutAndOpen(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("ORMO_API_KEY", "")
	t.Setenv("ORMO_API_URL", "")
	t.Setenv("ORMO_WEB_URL", "")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/summary":
			fmt.Fprint(w, `{"workspace":{"id":"ws-1","name":"Home Lab"},"machines":{"total":4,"online":3,"offline":1,"pending":0},"alerts":{"last24h":2,"critical24h":1}}`)
		case "/api/v1/machines":
			fmt.Fprint(w, `{"machines":[{"id":"dev-mini","name":"Mac Mini","hostname":"mini.local"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	if err := save(credentials{APIURL: server.URL, Key: "saved-key"}); err != nil {
		t.Fatal(err)
	}

	// whoami table + JSON
	var whoOut bytes.Buffer
	if err := showWhoami(context.Background(), nil, &whoOut); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Home Lab", server.URL, "saved login", "4 total (3 online, 1 offline, 0 pending)", "2 in last 24h (1 critical)"} {
		if !strings.Contains(whoOut.String(), want) {
			t.Errorf("whoami missing %q in %q", want, whoOut.String())
		}
	}

	var whoJSON bytes.Buffer
	if err := showWhoami(context.Background(), []string{"--json"}, &whoJSON); err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(whoJSON.Bytes(), &parsed); err != nil || parsed["source"] != "saved" {
		t.Fatalf("unexpected whoami json: %v %s", err, whoJSON.String())
	}

	// open --print
	var openOut bytes.Buffer
	if err := runOpen(context.Background(), []string{"mac-mini", "--print"}, &openOut); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(openOut.String()) != "http://localhost:3100/machines/dev-mini" {
		t.Fatalf("unexpected open URL: %q", openOut.String())
	}

	// dashboardBaseURL mapping
	if got, err := dashboardBaseURL("https://ingest-staging.ormo.dev"); err != nil || got != "https://staging.ormo.dev" {
		t.Fatalf("unexpected staging dashboard URL: %q %v", got, err)
	}
	if got, err := dashboardBaseURL("https://ingest.ormo.dev"); err != nil || got != "https://app.ormo.dev" {
		t.Fatalf("unexpected prod dashboard URL: %q %v", got, err)
	}

	// logout removes credentials file and is idempotent
	var logOut bytes.Buffer
	if err := runLogout(nil, &logOut); err != nil || !strings.Contains(logOut.String(), "Logged out") {
		t.Fatalf("unexpected logout output: %v %q", err, logOut.String())
	}
	path, _ := credentialsPath()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("credentials file still exists after logout")
	}
	var again bytes.Buffer
	if err := runLogout(nil, &again); err != nil || !strings.Contains(again.String(), "Not logged in") {
		t.Fatalf("unexpected second logout output: %v %q", err, again.String())
	}
}
