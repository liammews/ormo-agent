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

func TestEnrolForInstallRotatesWithANewCode(t *testing.T) {
	issued := []string{"ormo_first", "ormo_second"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tok := issued[0]
		issued = issued[1:]
		_ = json.NewEncoder(w).Encode(map[string]any{"token": tok})
	}))
	defer srv.Close()

	dir := filepath.Join(t.TempDir(), "state")
	cfg := Config{Endpoint: srv.URL + "/v1/ingest", InstallCode: "oic_1", StateDir: dir}
	if err := enrolForInstall(&cfg, srv.Client()); err != nil {
		t.Fatal(err)
	}
	// Reinstalling with a fresh code replaces the saved token rather than reusing it.
	cfg = Config{Endpoint: srv.URL + "/v1/ingest", InstallCode: "oic_2", StateDir: dir}
	if err := enrolForInstall(&cfg, srv.Client()); err != nil {
		t.Fatal(err)
	}
	if got := readSavedToken(dir); got != "ormo_second" {
		t.Fatalf("saved token = %q", got)
	}
	info, _ := os.Stat(dir)
	if info.Mode().Perm() != 0o700 {
		t.Errorf("state dir mode = %v", info.Mode().Perm())
	}
}

func TestEnrolForInstallSavesAGivenToken(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{Token: "ormo_given", StateDir: dir}
	if err := enrolForInstall(&cfg, nil); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(tokenPath(dir))
	if err != nil || info.Mode().Perm() != 0o600 || readSavedToken(dir) != "ormo_given" {
		t.Fatalf("token file: %v %v", err, info)
	}
	// With nothing new, a saved token is enough to install the service again.
	if err := enrolForInstall(&Config{StateDir: dir}, nil); err != nil {
		t.Fatal(err)
	}
	if err := enrolForInstall(&Config{StateDir: t.TempDir()}, nil); err == nil {
		t.Fatal("expected an error with no token anywhere")
	}
}

func TestServiceArgumentsNeverCarryTheToken(t *testing.T) {
	args := serviceArguments(Config{Endpoint: "https://x/v1/ingest", Token: "ormo_secret", StateDir: "/var/lib/ormo-agent", Interval: 5e9})
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "ormo_secret") || strings.Contains(joined, "-token") {
		t.Fatalf("token in service args: %v", args)
	}
	if !strings.Contains(joined, "-state-dir /var/lib/ormo-agent") {
		t.Fatalf("missing state dir: %v", args)
	}
}

func TestStateDirFor(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	home := map[string]string{"HOME": "/Users/sam"}
	cases := []struct {
		goos string
		root bool
		env  map[string]string
		want string
	}{
		{"darwin", false, home, "/Users/sam/Library/Application Support/ormo-agent"},
		{"darwin", true, home, "/Library/Application Support/ormo-agent"},
		{"linux", true, home, "/var/lib/ormo-agent"},
		{"linux", false, home, "/Users/sam/.config/ormo-agent"},
		{"linux", false, map[string]string{"HOME": "/h", "XDG_CONFIG_HOME": "/h/cfg"}, "/h/cfg/ormo-agent"},
	}
	for _, c := range cases {
		if got := stateDirFor(c.goos, c.root, env(c.env)); got != c.want {
			t.Errorf("%s root=%v: %q, want %q", c.goos, c.root, got, c.want)
		}
	}
}

func TestReenrolIfRejected(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "ormo_new", "deviceId": "dev_1", "name": "nas"})
	}))
	defer srv.Close()

	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := saveToken(dir, "ormo_old"); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Endpoint: srv.URL + "/v1/ingest", InstallCode: "oic_new", StateDir: dir, Token: "ormo_old"}

	// Anything but a 401 leaves the token alone.
	for _, err := range []error{
		&ingestHTTPError{Status: 500, Body: "oops"},
		&ingestHTTPError{Status: 400, Body: "bad"},
		os.ErrDeadlineExceeded,
	} {
		if tried, _ := reenrolIfRejected(&cfg, srv.Client(), err); tried {
			t.Errorf("tried to enrol after %v", err)
		}
	}
	// No code in the environment (a native install): nothing to try.
	noCode := cfg
	noCode.InstallCode = ""
	if tried, _ := reenrolIfRejected(&noCode, srv.Client(), &ingestHTTPError{Status: 401}); tried {
		t.Error("tried to enrol without a code")
	}
	if calls != 0 {
		t.Fatalf("redeemed %d times before the 401", calls)
	}

	// A rejected token with a code: redeem it, and save and use the new token.
	tried, err := reenrolIfRejected(&cfg, srv.Client(), &ingestHTTPError{Status: 401, Body: "Unknown device token"})
	if !tried || err != nil || calls != 1 {
		t.Fatalf("tried=%v err=%v calls=%d", tried, err, calls)
	}
	if cfg.Token != "ormo_new" || readSavedToken(dir) != "ormo_new" {
		t.Errorf("token = %q, saved = %q", cfg.Token, readSavedToken(dir))
	}
}
