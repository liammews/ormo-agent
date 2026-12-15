package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/kardianos/service"
)

// userSystemdUnit is the systemd unit for an install just for this user. kardianos/service's
// own template is for system units: it's wanted by multi-user.target, which a user's
// service manager never reaches, so the agent didn't start at login or boot. It also
// reads /etc/sysconfig, which is for system services, and puts StartLimitInterval
// under [Service], where systemd no longer reads it.
const userSystemdUnit = `[Unit]
Description={{Description}}
ConditionFileIsExecutable={{Path | cmdEscape}}
StartLimitIntervalSec=5
StartLimitBurst=10

[Service]
ExecStart={{Path | cmdEscape}}{{range Arguments}} {{. | cmd}}{{end}}
Restart=always
RestartSec=120

[Install]
WantedBy=default.target
`

// staleUserUnit reports whether a user unit was written by an earlier agent, with
// kardianos/service's system template.
func staleUserUnit(unit string) bool {
	return strings.Contains(unit, "WantedBy=multi-user.target") ||
		strings.Contains(unit, "EnvironmentFile=-/etc/sysconfig/")
}

// fixUserUnit turns a user unit written with kardianos/service's system template into
// userSystemdUnit, keeping its ExecStart and everything else as it was: wanted by
// default.target, no /etc/sysconfig, and the start limits under [Unit].
func fixUserUnit(unit string) string {
	var lines, limits []string
	for _, line := range strings.Split(unit, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "EnvironmentFile=-/etc/sysconfig/"):
		case strings.HasPrefix(trimmed, "StartLimitInterval="):
			limits = append(limits, "StartLimitIntervalSec="+strings.TrimPrefix(trimmed, "StartLimitInterval="))
		case strings.HasPrefix(trimmed, "StartLimitBurst="):
			limits = append(limits, trimmed)
		case trimmed == "WantedBy=multi-user.target":
			lines = append(lines, "WantedBy=default.target")
		default:
			lines = append(lines, line)
		}
	}
	if len(limits) == 0 {
		return strings.Join(lines, "\n")
	}
	// At the end of [Unit]: before the blank lines ahead of the next section.
	at := len(lines)
	for i, line := range lines {
		if i > 0 && strings.HasPrefix(strings.TrimSpace(line), "[") {
			at = i
			break
		}
	}
	for at > 0 && strings.TrimSpace(lines[at-1]) == "" {
		at--
	}
	out := append(append(append([]string{}, lines[:at]...), limits...), lines[at:]...)
	return strings.Join(out, "\n")
}

// systemctlUser runs systemctl --user; tests replace it.
var systemctlUser = func(args ...string) error {
	out, err := exec.Command("systemctl", append([]string{"--user"}, args...)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl --user %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// repairUserUnit fixes a stale user unit at path (see fixUserUnit). It disables the
// unit first, while the old one still says multi-user.target, so the link systemd made
// there goes; then rewrites it, reloads systemd and enables it again. A running agent
// keeps running. It reports whether it changed the unit.
func repairUserUnit(path string) (bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if !staleUserUnit(string(raw)) {
		return false, nil
	}
	unit := filepath.Base(path)
	if err := systemctlUser("disable", unit); err != nil {
		return false, err
	}
	if err := os.WriteFile(path, []byte(fixUserUnit(string(raw))), 0o644); err != nil {
		_ = systemctlUser("enable", unit)
		return false, err
	}
	if err := systemctlUser("daemon-reload"); err != nil {
		return true, err
	}
	return true, systemctlUser("enable", unit)
}

// userUnitPath is where kardianos/service writes the user unit.
func userUnitPath(name string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "systemd", "user", name+".service"), nil
}

// repairService repairs this user's systemd unit if it's stale. Nothing to do for a
// system service, or anywhere but systemd.
func repairService(svc service.Service) (bool, error) {
	if svc.Platform() != "linux-systemd" || isAdmin() {
		return false, nil
	}
	path, err := userUnitPath("ormo-agent")
	if err != nil {
		return false, err
	}
	return repairUserUnit(path)
}

// reportUnitRepair runs repairService and says what happened. A failed repair leaves
// the agent running as it was, so it's a warning, never an error.
func reportUnitRepair(svc service.Service) {
	repaired, err := repairService(svc)
	switch {
	case err != nil:
		fmt.Fprintf(os.Stderr, "Warning: couldn't fix the ormo-agent user service, so it may not start after a reboot (%v).\n"+
			"Fix it by hand: systemctl --user disable ormo-agent, change WantedBy=multi-user.target to\n"+
			"WantedBy=default.target in ~/.config/systemd/user/ormo-agent.service, then run\n"+
			"systemctl --user daemon-reload && systemctl --user enable ormo-agent\n", err)
	case repaired:
		fmt.Println("Fixed the ormo-agent user service so it starts when you log in. " +
			"It was set to start with multi-user.target, which a user's services never reach.")
	}
}
