package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/shirou/gopsutil/v4/host"
)

const bootStateFileName = "boot.json"

// bootState is what the agent remembers about the boot it runs in, to tell at the next
// start whether the machine restarted, and whether it shut down cleanly first.
type bootState struct {
	// The kernel's id for this boot (Linux boot_id, macOS kern.bootsessionuuid). Empty
	// where there's none (Windows), and then uptime decides.
	BootID string `json:"bootId,omitempty"`
	// Seconds since boot when saved. Uptime only grows within a boot, whatever the
	// clock does, so a smaller one means a restart.
	UptimeSec uint64 `json:"uptimeSec"`
	// Set when the agent was told to stop (the system shutting down, a service stop);
	// cleared as soon as it starts again.
	CleanStop bool `json:"cleanStop,omitempty"`
}

// rebootedSince reports whether the machine has restarted since prev was saved.
func rebootedSince(prev bootState, bootID string, uptimeSec uint64) bool {
	if prev.BootID != "" && bootID != "" {
		return prev.BootID != bootID
	}
	return uptimeSec < prev.UptimeSec
}

func readBootState(stateDir string) (bootState, bool) {
	data, err := os.ReadFile(filepath.Join(stateDir, bootStateFileName))
	if err != nil {
		return bootState{}, false
	}
	var s bootState
	if json.Unmarshal(data, &s) != nil {
		return bootState{}, false
	}
	return s, true
}

// writeBootState saves the state and flushes it to disk: at shutdown there's only a
// moment before the machine goes down.
func writeBootState(stateDir string, s bootState) error {
	if stateDir == "" {
		return nil
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	path := filepath.Join(stateDir, bootStateFileName)
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	// Make the rename itself durable. Windows can't open a directory for this; NTFS
	// commits the rename on its own.
	if dir, err := os.Open(stateDir); err == nil {
		_ = dir.Sync()
		dir.Close()
	}
	return nil
}

func currentUptime() uint64 {
	up, err := host.Uptime()
	if err != nil {
		return 0
	}
	return up
}

// BootTracker notices restarts and records clean shutdowns.
type BootTracker struct {
	stateDir string
	bootID   string
	// Last uptime written, so Windows (no boot id) doesn't rewrite the file each beat.
	lastSaved time.Time
}

func NewBootTracker(stateDir string) *BootTracker {
	return &BootTracker{stateDir: stateDir, bootID: currentBootID()}
}

// Start runs when the agent starts. It returns a reboot event when the machine
// restarted since the agent last ran, and clears the clean-stop note either way, so an
// agent restart (`ormo-agent update`, say) can't make a later crash look clean.
// There's no event the first time the agent runs: it can't know.
func (b *BootTracker) Start(now time.Time) *MachineEvent {
	uptime := currentUptime()
	prev, known := readBootState(b.stateDir)
	_ = writeBootState(b.stateDir, bootState{BootID: b.bootID, UptimeSec: uptime})
	b.lastSaved = now
	if !known || uptime == 0 || !rebootedSince(prev, b.bootID, uptime) {
		return nil
	}
	clean := prev.CleanStop
	bootedAt := now.Add(-time.Duration(uptime) * time.Second)
	id := b.bootID
	if id == "" {
		id = fmt.Sprintf("%d", bootedAt.Unix())
	}
	return &MachineEvent{ID: "reboot-" + id, Kind: "reboot", At: eventTime(bootedAt), Clean: &clean}
}

// Tick keeps the saved uptime fresh where there's no boot id to compare.
func (b *BootTracker) Tick(now time.Time) {
	if b.bootID != "" || now.Sub(b.lastSaved) < 10*time.Minute {
		return
	}
	if up := currentUptime(); up > 0 {
		_ = writeBootState(b.stateDir, bootState{BootID: b.bootID, UptimeSec: up})
		b.lastSaved = now
	}
}

// Stopping records that the agent was told to stop, before anything else happens: on
// Windows a shutdown gives services only a few seconds.
func (b *BootTracker) Stopping() {
	_ = writeBootState(b.stateDir, bootState{BootID: b.bootID, UptimeSec: currentUptime(), CleanStop: true})
}
