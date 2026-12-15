package main

import (
	"runtime"
	"testing"
)

func TestServiceConfigSystemdScript(t *testing.T) {
	user := serviceConfigFor(Config{}, true)
	_, custom := user.Option["SystemdScript"]
	if want := runtime.GOOS == "linux"; custom != want {
		t.Errorf("user service has a custom systemd unit: %v, want %v", custom, want)
	}
	// Machine-wide installs keep kardianos/service's system unit (multi-user.target).
	if _, ok := serviceConfigFor(Config{}, false).Option["SystemdScript"]; ok {
		t.Error("system service has a custom systemd unit")
	}
}

// wantUserUnit is userSystemdUnit as written for a test install.
const wantUserUnit = `[Unit]
Description=Lightweight telemetry agent for ormo-monitor.
ConditionFileIsExecutable=/home/me/.local/bin/ormo-agent
StartLimitIntervalSec=5
StartLimitBurst=10

[Service]
ExecStart=/home/me/.local/bin/ormo-agent "-endpoint" "https://ormo.example/v1/ingest" "-state-dir" "/home/me/.config/ormo-agent" "-interval" "5s"
Restart=always
RestartSec=120

[Install]
WantedBy=default.target
`

// oldUserUnit is what agents up to 0.9.0 wrote for the same install.
const oldUserUnit = `[Unit]
Description=Lightweight telemetry agent for ormo-monitor.
ConditionFileIsExecutable=/home/me/.local/bin/ormo-agent

[Service]
StartLimitInterval=5
StartLimitBurst=10
ExecStart=/home/me/.local/bin/ormo-agent "-endpoint" "https://ormo.example/v1/ingest" "-state-dir" "/home/me/.config/ormo-agent" "-interval" "5s"
Restart=always
RestartSec=120
EnvironmentFile=-/etc/sysconfig/ormo-agent

[Install]
WantedBy=multi-user.target
`

func TestStaleUserUnit(t *testing.T) {
	if !staleUserUnit(oldUserUnit) {
		t.Error("old unit not seen as stale")
	}
	if staleUserUnit(wantUserUnit) {
		t.Error("current unit seen as stale")
	}
}

func TestFixUserUnit(t *testing.T) {
	if got := fixUserUnit(oldUserUnit); got != wantUserUnit {
		t.Errorf("fixUserUnit:\n%s\nwant:\n%s", got, wantUserUnit)
	}
	if got := fixUserUnit(wantUserUnit); got != wantUserUnit {
		t.Errorf("fixUserUnit changed a current unit:\n%s", got)
	}
}
