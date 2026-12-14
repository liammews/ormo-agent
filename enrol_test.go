package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRedeemURL(t *testing.T) {
	cases := map[string]string{
		"https://stage.ormo.dev/v1/ingest":      "https://stage.ormo.dev/v1/install/redeem",
		"https://stage.ormo.dev/v1/ingest/":     "https://stage.ormo.dev/v1/install/redeem",
		"http://10.0.0.5:4100/ormo/v1/ingest?x": "http://10.0.0.5:4100/ormo/v1/install/redeem",
	}
	for in, want := range cases {
		got, err := redeemURL(in)
		if err != nil || got != want {
			t.Errorf("redeemURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := redeemURL("not a url"); err == nil {
		t.Error("expected an error for a bad endpoint")
	}
}

func TestEnsureTokenRedeemsOnceAndSaves(t *testing.T) {
	calls := 0
	var got redeemRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/v1/install/redeem" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "ormo_abc", "deviceId": "dev_1", "name": "nas"})
	}))
	defer srv.Close()

	t.Setenv("ORMO_HOSTNAME", "tower")
	dir := filepath.Join(t.TempDir(), "state")
	cfg := Config{Endpoint: srv.URL + "/v1/ingest", InstallCode: "oic_123", StateDir: dir, Name: "NAS"}
	if err := ensureToken(&cfg, srv.Client()); err != nil {
		t.Fatalf("ensureToken: %v", err)
	}
	if cfg.Token != "ormo_abc" {
		t.Fatalf("token = %q", cfg.Token)
	}
	if got.Code != "oic_123" || got.Hostname != "tower" || got.Name != "NAS" || got.OS == "" || got.Arch == "" {
		t.Errorf("unexpected redeem body %+v", got)
	}
	info, err := os.Stat(filepath.Join(dir, "token"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("token file: %v, mode %v", err, info.Mode().Perm())
	}

	// A restart reads the saved token and never spends the code again.
	again := Config{Endpoint: cfg.Endpoint, InstallCode: "oic_123", StateDir: dir}
	if err := ensureToken(&again, srv.Client()); err != nil || again.Token != "ormo_abc" {
		t.Fatalf("second start: %v, token %q", err, again.Token)
	}
	if calls != 1 {
		t.Errorf("redeemed %d times, want 1", calls)
	}
}

func TestEnsureTokenExplainsAUsedCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"Install code is invalid, expired, or already used"}`))
	}))
	defer srv.Close()
	cfg := Config{Endpoint: srv.URL + "/v1/ingest", InstallCode: "oic_used", StateDir: t.TempDir()}
	err := ensureToken(&cfg, srv.Client())
	if err == nil || !strings.Contains(err.Error(), "create a new one") {
		t.Fatalf("err = %v", err)
	}
}

func TestEnsureTokenNeedsSomethingToGoOn(t *testing.T) {
	cfg := Config{Endpoint: "https://x/v1/ingest"}
	if err := ensureToken(&cfg, nil); err == nil {
		t.Fatal("expected an error with no token and no code")
	}
	cfg = Config{Endpoint: "https://x/v1/ingest", InstallCode: "oic_1"}
	if err := ensureToken(&cfg, nil); err == nil || !strings.Contains(err.Error(), "ORMO_STATE_DIR") {
		t.Fatalf("expected a state dir error, got %v", err)
	}
	cfg = Config{Token: "ormo_given"}
	if err := ensureToken(&cfg, nil); err != nil || cfg.Token != "ormo_given" {
		t.Fatalf("explicit token: %v", err)
	}
}
