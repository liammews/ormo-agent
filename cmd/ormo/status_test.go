package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStatusUsesSavedLogin(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("ORMO_API_KEY", "")
	t.Setenv("ORMO_API_URL", "")
	var out bytes.Buffer
	if err := showStatus(context.Background(), nil, &out); err == nil || !strings.Contains(err.Error(), "ormo login") {
		t.Fatal("expected sign-in instruction for missing login")
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/api/v1/machines" || r.Header.Get("Authorization") != "Bearer saved" {
			t.Error("unexpected fleet request")
		}
		fmt.Fprint(w, `{"machines":[{"name":"Studio Mini","hostname":"mini","os":"darwin","status":"online","metrics":{"uptimeSec":183600,"cpuPct":0,"memPct":32},"group":{"name":"Lab"}},{"name":"Build\nnode","hostname":"builder","os":"linux","status":"offline","metrics":{"uptimeSec":1},"group":null},{"name":"new","status":"pending","hostname":"new","os":"linux"}]}`)
	}))
	defer server.Close()
	if err := save(credentials{APIURL: server.URL, Key: "saved"}); err != nil {
		t.Fatal(err)
	}
	if err := showStatus(context.Background(), nil, &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 5 || strings.Join(strings.Fields(lines[2]), " ") != "Studio Mini │ online │ 2d 3h │ 0% │ 32% │ — │ mini │ darwin │ Lab" ||
		strings.Join(strings.Fields(lines[3]), " ") != "Buildnode │ offline │ — │ — │ — │ — │ builder │ linux │ —" ||
		strings.Join(strings.Fields(lines[4]), " ") != "new │ pending │ — │ — │ — │ never │ new │ linux │ —" {
		t.Fatalf("unexpected table: %s", out.String())
	}
	t.Setenv("ORMO_API_URL", "https://other.example")
	if _, err := currentCredentials(); err == nil {
		t.Fatal("saved key allowed on a different server")
	}
}

func TestStatusEmptyWorkspace(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer env-key" {
			t.Error("missing environment key")
		}
		fmt.Fprint(w, `{"machines":[]}`)
	}))
	defer server.Close()
	t.Setenv("ORMO_API_URL", server.URL)
	t.Setenv("ORMO_API_KEY", "env-key")
	var out bytes.Buffer
	if err := showStatus(context.Background(), nil, &out); err != nil || out.String() != "No machines in this workspace.\n" {
		t.Fatalf("unexpected empty workspace: %v, %q", err, out.String())
	}
}

func TestSingleMachineStatus(t *testing.T) {
	const id = "unit/1"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer unit-key" {
			t.Error("missing authentication")
		}
		switch r.URL.EscapedPath() {
		case "/api/v1/machines":
			fmt.Fprint(w, `{"machines":[{"id":"unit/1","name":"Mac Mini","hostname":"lab.local"}]}`)
		case "/api/v1/machines/unit%2F1":
			fmt.Fprint(w, `{"id":"unit/1","name":"Mac Mini","status":"offline","metrics":{"uptimeSec":90000,"cpuPct":0,"tempC":0},"cpu":{"model":"Apple M4","cores":10},"topProcesses":[{"name":"worker","pid":17}]}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("ORMO_API_URL", server.URL)
	t.Setenv("ORMO_API_KEY", "unit-key")
	for _, selector := range []string{"mac-mini", "MAC MINI", "LAB.local", id} {
		var out bytes.Buffer
		if err := showStatus(context.Background(), []string{selector}, &out); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"Mac Mini", "offline", "LAST REPORTED VALUE", "1d 1h", "Apple M4", "0.0 °C", "worker"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("missing %q in %q", want, out.String())
			}
		}
	}
}

func TestMachineLookupErrors(t *testing.T) {
	fleet := []machine{{ID: "id-1", Name: "Mac Mini"}, {ID: "id-2", Hostname: "mac-mini"}}
	if _, err := resolveMachine(fleet, "mac-mini"); err == nil || !strings.Contains(err.Error(), "id-1") || !strings.Contains(err.Error(), "id-2") {
		t.Fatal("expected both disambiguating IDs")
	}
	if _, err := resolveMachine(fleet, "missing"); err == nil || !strings.Contains(err.Error(), "no machine") {
		t.Fatal("expected unknown-machine error")
	}
}

func TestStatusJSONFleetAndSingleMachine(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/machines":
			fmt.Fprint(w, `{"machines":[{"id":"dev-1","name":"Mac Mini","hostname":"mini.local","status":"online","metrics":{"uptimeSec":1846800,"cpuPct":12.5}}],"groups":[]}`)
		case "/api/v1/machines/dev-1":
			fmt.Fprint(w, `{"id":"dev-1","name":"Mac Mini","hostname":"mini.local","status":"online","metrics":{"uptimeSec":1846800,"cpuPct":12.5},"containers":[{"name":"caddy","state":"running"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("ORMO_API_URL", server.URL)
	t.Setenv("ORMO_API_KEY", "json-key")

	// Fleet JSON
	var fleetOut bytes.Buffer
	if err := showStatus(context.Background(), []string{"--json"}, &fleetOut); err != nil {
		t.Fatal(err)
	}
	var fleetParsed struct {
		Machines []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"machines"`
	}
	if err := json.Unmarshal(fleetOut.Bytes(), &fleetParsed); err != nil {
		t.Fatalf("invalid fleet json: %v\n%s", err, fleetOut.String())
	}
	if len(fleetParsed.Machines) != 1 || fleetParsed.Machines[0].ID != "dev-1" || fleetParsed.Machines[0].Status != "online" {
		t.Fatalf("unexpected fleet json: %+v", fleetParsed)
	}

	// Single machine JSON with flag before or after selector
	for _, args := range [][]string{{"mac-mini", "--json"}, {"--json", "mac-mini"}} {
		var out bytes.Buffer
		if err := showStatus(context.Background(), args, &out); err != nil {
			t.Fatalf("args %v failed: %v", args, err)
		}
		var detailParsed struct {
			ID      string `json:"id"`
			Status  string `json:"status"`
			Metrics struct {
				UptimeSec int64 `json:"uptimeSec"`
			} `json:"metrics"`
			Containers []struct {
				Name string `json:"name"`
			} `json:"containers"`
		}
		if err := json.Unmarshal(out.Bytes(), &detailParsed); err != nil {
			t.Fatalf("invalid detail json for %v: %v\n%s", args, err, out.String())
		}
		if detailParsed.ID != "dev-1" || detailParsed.Status != "online" || detailParsed.Metrics.UptimeSec != 1846800 || len(detailParsed.Containers) != 1 {
			t.Fatalf("unexpected detail json for %v: %+v", args, detailParsed)
		}
		if strings.Contains(out.String(), "\x1b") {
			t.Fatalf("json output contains terminal escapes: %q", out.String())
		}
	}
}
