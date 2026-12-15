package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kardianos/service"
)

// fakeSystemctl puts a systemctl on PATH that logs its arguments, and points HOME at
// a temp dir, so kardianos/service writes the user unit there.
func fakeSystemctl(t *testing.T) (home string, calls func() []string) {
	t.Helper()
	dir := t.TempDir()
	home = t.TempDir()
	log := filepath.Join(dir, "calls")
	script := "#!/bin/sh\necho \"$*\" >> " + log + "\n"
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", home)
	return home, func() []string {
		raw, _ := os.ReadFile(log)
		var out []string
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if line != "" && !strings.HasPrefix(line, "--version") {
				out = append(out, line)
			}
		}
		return out
	}
}

func TestUserUnitInstall(t *testing.T) {
	home, calls := fakeSystemctl(t)
	cfg := Config{Endpoint: "https://ormo.example/v1/ingest", StateDir: "/home/me/.config/ormo-agent", Interval: 5 * time.Second}
	svcCfg := serviceConfigFor(cfg, true)
	svcCfg.Executable = "/home/me/.local/bin/ormo-agent"
	svc, err := service.New(&agentProgram{cfg: cfg}, svcCfg)
	if err != nil {
		t.Fatal(err)
	}
	if svc.Platform() != "linux-systemd" {
		t.Skipf("not systemd here (%s)", svc.Platform())
	}
	if err := svc.Install(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(home, ".config/systemd/user/ormo-agent.service"))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != wantUserUnit {
		t.Errorf("unit:\n%s\nwant:\n%s", raw, wantUserUnit)
	}
	if staleUserUnit(string(raw)) {
		t.Error("a freshly written unit counts as stale")
	}
	want := []string{"enable --user ormo-agent.service", "daemon-reload --user"}
	if got := calls(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("systemctl calls = %q, want %q", got, want)
	}
}

func fakeSystemctlUser(t *testing.T, fail string) *[]string {
	t.Helper()
	var calls []string
	prev := systemctlUser
	systemctlUser = func(args ...string) error {
		call := strings.Join(args, " ")
		calls = append(calls, call)
		if call == fail {
			return errors.New("refused")
		}
		return nil
	}
	t.Cleanup(func() { systemctlUser = prev })
	return &calls
}

func writeUnit(t *testing.T, unit string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ormo-agent.service")
	if err := os.WriteFile(path, []byte(unit), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRepairUserUnit(t *testing.T) {
	calls := fakeSystemctlUser(t, "")
	path := writeUnit(t, oldUserUnit)

	repaired, err := repairUserUnit(path)
	if err != nil || !repaired {
		t.Fatalf("repairUserUnit = %v, %v; want true, nil", repaired, err)
	}
	if raw, _ := os.ReadFile(path); string(raw) != wantUserUnit {
		t.Errorf("unit after repair:\n%s\nwant:\n%s", raw, wantUserUnit)
	}
	want := []string{"disable ormo-agent.service", "daemon-reload", "enable ormo-agent.service"}
	if strings.Join(*calls, "|") != strings.Join(want, "|") {
		t.Errorf("systemctl --user calls = %q, want %q", *calls, want)
	}

	// Already repaired: nothing to do.
	repaired, err = repairUserUnit(path)
	if err != nil || repaired || len(*calls) != len(want) {
		t.Fatalf("second repairUserUnit = %v, %v, calls %q; want nothing done", repaired, err, *calls)
	}
}

func TestRepairUserUnitDisableRefused(t *testing.T) {
	fakeSystemctlUser(t, "disable ormo-agent.service")
	path := writeUnit(t, oldUserUnit)
	if repaired, err := repairUserUnit(path); err == nil || repaired {
		t.Fatalf("repairUserUnit = %v, %v; want an error", repaired, err)
	}
	if raw, _ := os.ReadFile(path); string(raw) != oldUserUnit {
		t.Errorf("unit changed though disable failed:\n%s", raw)
	}
}

func TestRepairUserUnitNoUnit(t *testing.T) {
	calls := fakeSystemctlUser(t, "")
	repaired, err := repairUserUnit(filepath.Join(t.TempDir(), "ormo-agent.service"))
	if err != nil || repaired || len(*calls) != 0 {
		t.Fatalf("repairUserUnit on no unit = %v, %v, calls %q", repaired, err, *calls)
	}
}
