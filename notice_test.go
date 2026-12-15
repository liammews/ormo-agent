package main

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kardianos/service"
)

func TestInstalledNotice(t *testing.T) {
	if got := installedNotice(nil, false, "https://x"); got != "" {
		t.Fatalf("no service: %q", got)
	}

	running := installedNotice([]serviceScope{{user: true, status: service.StatusRunning}}, false, "https://stage.ormo.dev")
	for _, want := range []string{"reporting to https://stage.ormo.dev", "It's running", "  ormo-agent update ", "--endpoint"} {
		if !strings.Contains(running, want) {
			t.Errorf("running notice lacks %q:\n%s", want, running)
		}
	}
	if strings.Contains(running, "sudo") {
		t.Errorf("a user service needs no sudo:\n%s", running)
	}

	stopped := installedNotice([]serviceScope{{user: true, status: service.StatusStopped}}, false, "")
	if !strings.Contains(stopped, "Start it with: ormo-agent --service start") || strings.Contains(stopped, "reporting to") {
		t.Errorf("stopped notice:\n%s", stopped)
	}

	// The machine's service, seen by another user: sudo, and no guess at its state.
	system := installedNotice([]serviceScope{{user: false, status: service.StatusStopped}}, false, "")
	if !strings.Contains(system, "sudo ormo-agent update") || strings.Contains(system, "stopped") {
		t.Errorf("system notice:\n%s", system)
	}
	if asRoot := installedNotice([]serviceScope{{user: false, status: service.StatusRunning}}, true, ""); strings.Contains(asRoot, "sudo") {
		t.Errorf("root needs no sudo:\n%s", asRoot)
	}
}

func TestDisplayServer(t *testing.T) {
	for in, want := range map[string]string{
		"https://stage.ormo.dev/v1/ingest":  "https://stage.ormo.dev",
		"https://stage.ormo.dev/v1/ingest/": "https://stage.ormo.dev",
		"https://x.example/sub/v1/ingest":   "https://x.example/sub",
	} {
		if got := displayServer(in); got != want {
			t.Errorf("displayServer(%q) = %q", in, got)
		}
	}
}

// Run by hand with no server given, the agent uses the one the installed agent saved.
func TestSavedEndpointIsTheDefault(t *testing.T) {
	dir := t.TempDir()
	saveEndpoint(dir, "https://stage.ormo.dev/v1/ingest")
	t.Setenv("ORMO_ENDPOINT", "")
	t.Setenv("ORMO_STATE_DIR", dir)
	t.Setenv("ORMO_DEVICE_ID", "test")
	for name, tc := range map[string]struct {
		args []string
		env  string
		want string
	}{
		"saved":    {nil, "", "https://stage.ormo.dev/v1/ingest"},
		"flag":     {[]string{"-endpoint", "https://other.example"}, "", "https://other.example/v1/ingest"},
		"env":      {nil, "https://env.example", "https://env.example/v1/ingest"},
		"no saved": {[]string{"-state-dir", filepath.Join(dir, "empty")}, "", "http://localhost:4000/v1/ingest"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("ORMO_ENDPOINT", tc.env)
			cfg := loadConfigFrom(t, tc.args)
			if cfg.Endpoint != tc.want {
				t.Fatalf("endpoint %q, want %q", cfg.Endpoint, tc.want)
			}
		})
	}
}

// loadConfigFrom runs loadConfig with these arguments and a fresh flag set.
func loadConfigFrom(t *testing.T, args []string) Config {
	t.Helper()
	oldArgs, oldFlags := os.Args, flag.CommandLine
	t.Cleanup(func() { os.Args, flag.CommandLine = oldArgs, oldFlags })
	os.Args = append([]string{"ormo-agent"}, args...)
	flag.CommandLine = flag.NewFlagSet("ormo-agent", flag.ContinueOnError)
	return loadConfig()
}

// statusOnly is a service whose Status is all that's asked of it.
type statusOnly struct {
	service.Service
	status service.Status
	err    error
}

func (s statusOnly) Status() (service.Status, error) { return s.status, s.err }

func TestServiceStatus(t *testing.T) {
	cases := []struct {
		name      string
		svc       statusOnly
		installed bool
	}{
		{"running", statusOnly{status: service.StatusRunning}, true},
		{"stopped", statusOnly{status: service.StatusStopped}, true},
		{"not installed", statusOnly{err: service.ErrNotInstalled}, false},
		// SysV with no `service` command (a container): nothing to restart.
		{"no service manager", statusOnly{err: errors.New(`exec: "service": executable file not found in $PATH`)}, false},
		{"systemd unit failed", statusOnly{err: errors.New("service in failed state")}, true},
	}
	for _, c := range cases {
		if _, installed := serviceStatus(c.svc); installed != c.installed {
			t.Errorf("%s: installed = %v", c.name, installed)
		}
		if c.installed {
			continue
		}
		if err := restartService(c.svc); !errors.Is(err, errNoService) {
			t.Errorf("%s: restart = %v, want errNoService", c.name, err)
		}
	}
}
