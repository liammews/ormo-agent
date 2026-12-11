package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Package update checks run in the background every few hours, never on the
// heartbeat path. Only packages with an update waiting are reported.

const (
	packageCheckInterval = 3 * time.Hour
	packageFirstCheck    = 45 * time.Second
	packageCheckTimeout  = 3 * time.Minute
	maxPackageUpdates    = 5000
)

type PackageUpdate struct {
	Name      string `json:"name"`
	Current   string `json:"current"`
	Available string `json:"available"`
}

type PackageCheck struct {
	Manager   string          `json:"manager"`
	Status    string          `json:"status"`
	Message   string          `json:"message,omitempty"`
	CheckedAt string          `json:"checkedAt"`
	Updates   []PackageUpdate `json:"updates"`
}

// PackageChecker runs checks on its own schedule and hands the latest result to
// the next heartbeat, once.
type PackageChecker struct {
	mu      sync.Mutex
	pending *PackageCheck
	running bool
	lastRun time.Time
	started time.Time
}

func NewPackageChecker() *PackageChecker {
	return &PackageChecker{started: time.Now()}
}

// Tick starts a check in the background when one is due. enabled comes from the
// workspace's data collection settings.
func (p *PackageChecker) Tick(ctx context.Context, enabled bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !enabled {
		// Turning it back on deletes nothing agent-side, but the server dropped the
		// stored list, so start over and check again shortly after re-enabling.
		p.pending = nil
		p.lastRun = time.Time{}
		p.started = time.Now()
		return
	}
	if p.running {
		return
	}
	now := time.Now()
	due := p.lastRun.IsZero() && now.Sub(p.started) >= packageFirstCheck ||
		!p.lastRun.IsZero() && now.Sub(p.lastRun) >= packageCheckInterval
	if !due {
		return
	}
	p.running = true
	p.lastRun = now
	go func() {
		cctx, cancel := context.WithTimeout(ctx, packageCheckTimeout)
		defer cancel()
		result := checkPackages(cctx)
		p.mu.Lock()
		defer p.mu.Unlock()
		p.running = false
		if result != nil {
			p.pending = result
		}
	}()
}

// Take returns a finished check once, for the next heartbeat.
func (p *PackageChecker) Take() *PackageCheck {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.pending
	p.pending = nil
	return out
}

// Retry puts a check back when the heartbeat carrying it failed to send.
func (p *PackageChecker) Retry(c *PackageCheck) {
	if c == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pending == nil {
		p.pending = c
	}
}

// checkPackages returns nil when no supported package manager is found.
func checkPackages(ctx context.Context) *PackageCheck {
	if runtime.GOOS == "darwin" {
		if has("brew") {
			u, err := checkBrew(ctx)
			return finish("brew", u, err)
		}
		return nil
	}
	if runtime.GOOS != "linux" {
		return nil
	}
	switch {
	case has("pacman"):
		if !has("checkupdates") {
			return unavailable("pacman", "Install pacman-contrib to check for updates (it provides checkupdates).")
		}
		u, err := checkPacman(ctx)
		return finish("pacman", u, err)
	case has("apt"):
		u, err := checkApt(ctx)
		return finish("apt", u, err)
	case has("dnf"):
		u, err := checkDnf(ctx)
		return finish("dnf", u, err)
	case has("apk"):
		u, err := checkApk(ctx)
		return finish("apk", u, err)
	}
	return nil
}

func has(bin string) bool {
	_, err := exec.LookPath(bin)
	return err == nil
}

func unavailable(manager, msg string) *PackageCheck {
	return &PackageCheck{
		Manager:   manager,
		Status:    "unavailable",
		Message:   msg,
		CheckedAt: time.Now().UTC().Format(time.RFC3339),
		Updates:   []PackageUpdate{},
	}
}

func finish(manager string, updates []PackageUpdate, err error) *PackageCheck {
	if err != nil {
		msg := err.Error()
		if len(msg) > 280 {
			msg = msg[:280]
		}
		return unavailable(manager, "Update check failed: "+msg)
	}
	if updates == nil {
		updates = []PackageUpdate{}
	}
	if len(updates) > maxPackageUpdates {
		updates = updates[:maxPackageUpdates]
	}
	return &PackageCheck{
		Manager:   manager,
		Status:    "ok",
		CheckedAt: time.Now().UTC().Format(time.RFC3339),
		Updates:   updates,
	}
}

// run executes a command quietly. okCodes lists non-zero exit codes that still
// mean success (checkupdates exits 2 for "no updates", dnf 100 for "updates").
func run(ctx context.Context, env []string, name string, args []string, okCodes ...int) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			for _, c := range okCodes {
				if exitErr.ExitCode() == c {
					return string(out), nil
				}
			}
			stderr := strings.TrimSpace(string(exitErr.Stderr))
			if stderr != "" {
				return "", errors.New(stderr)
			}
		}
		return "", err
	}
	return string(out), nil
}

// checkupdates prints "name old -> new" and uses a temporary copy of the sync
// database, so it never touches the system's.
func checkPacman(ctx context.Context) ([]PackageUpdate, error) {
	out, err := run(ctx, nil, "checkupdates", nil, 2)
	if err != nil {
		return nil, err
	}
	var updates []PackageUpdate
	for _, line := range lines(out) {
		f := strings.Fields(line)
		if len(f) >= 4 && f[2] == "->" {
			updates = append(updates, PackageUpdate{Name: f[0], Current: f[1], Available: f[3]})
		}
	}
	return updates, nil
}

// "name/suite 1.2.3 amd64 [upgradable from: 1.2.2]". Only as fresh as the system's
// own package lists (most distros refresh them daily).
var aptLine = regexp.MustCompile(`^([^/\s]+)/\S+\s+(\S+)\s+\S+\s+\[upgradable from:\s*([^\]]+)\]`)

func checkApt(ctx context.Context) ([]PackageUpdate, error) {
	out, err := run(ctx, []string{"LANG=C", "LC_ALL=C"}, "apt", []string{"list", "--upgradable"})
	if err != nil {
		return nil, err
	}
	var updates []PackageUpdate
	for _, line := range lines(out) {
		if m := aptLine.FindStringSubmatch(line); m != nil {
			updates = append(updates, PackageUpdate{Name: m[1], Current: strings.TrimSpace(m[3]), Available: m[2]})
		}
	}
	return updates, nil
}

// dnf lists available versions only; installed versions come from one rpm query.
func checkDnf(ctx context.Context) ([]PackageUpdate, error) {
	out, err := run(ctx, nil, "dnf", []string{"-q", "check-update"}, 100)
	if err != nil {
		return nil, err
	}
	installed := map[string]string{}
	if rpmOut, err := run(ctx, nil, "rpm", []string{"-qa", "--qf", "%{NAME}.%{ARCH} %{VERSION}-%{RELEASE}\\n"}); err == nil {
		for _, line := range lines(rpmOut) {
			if f := strings.Fields(line); len(f) == 2 {
				installed[f[0]] = f[1]
			}
		}
	}
	var updates []PackageUpdate
	for _, line := range lines(out) {
		// "name.arch version repo"; stop at the "Obsoleting Packages" section.
		if strings.HasPrefix(line, "Obsoleting") {
			break
		}
		f := strings.Fields(line)
		if len(f) != 3 {
			continue
		}
		name := f[0]
		if i := strings.LastIndex(name, "."); i > 0 {
			name = name[:i]
		}
		updates = append(updates, PackageUpdate{Name: name, Current: installed[f[0]], Available: f[1]})
	}
	return updates, nil
}

// "name-1.2.3-r1 x86_64 {origin} (license) [upgradable from: name-1.2.2-r0]"
var apkLine = regexp.MustCompile(`^(\S+)\s+\S+\s+\{[^}]*\}\s+\([^)]*\)\s+\[upgradable from:\s*(\S+)\]`)
var apkVersion = regexp.MustCompile(`^(.+)-([^-]+-r\d+)$`)

func checkApk(ctx context.Context) ([]PackageUpdate, error) {
	out, err := run(ctx, nil, "apk", []string{"list", "-u"})
	if err != nil {
		return nil, err
	}
	var updates []PackageUpdate
	for _, line := range lines(out) {
		m := apkLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		next := apkVersion.FindStringSubmatch(m[1])
		prev := apkVersion.FindStringSubmatch(m[2])
		if next == nil || prev == nil {
			continue
		}
		updates = append(updates, PackageUpdate{Name: next[1], Current: prev[2], Available: next[2]})
	}
	return updates, nil
}

// brew knows what its last `brew update` fetched; we don't trigger one.
func checkBrew(ctx context.Context) ([]PackageUpdate, error) {
	out, err := run(ctx, []string{"HOMEBREW_NO_AUTO_UPDATE=1", "HOMEBREW_NO_ENV_HINTS=1"}, "brew", []string{"outdated", "--json=v2"})
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Formulae []struct {
			Name              string   `json:"name"`
			InstalledVersions []string `json:"installed_versions"`
			CurrentVersion    string   `json:"current_version"`
		} `json:"formulae"`
		Casks []struct {
			Name              string   `json:"name"`
			InstalledVersions []string `json:"installed_versions"`
			CurrentVersion    string   `json:"current_version"`
		} `json:"casks"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		return nil, err
	}
	var updates []PackageUpdate
	add := func(name string, installed []string, current string) {
		cur := ""
		if len(installed) > 0 {
			cur = installed[len(installed)-1]
		}
		updates = append(updates, PackageUpdate{Name: name, Current: cur, Available: current})
	}
	for _, f := range parsed.Formulae {
		add(f.Name, f.InstalledVersions, f.CurrentVersion)
	}
	for _, c := range parsed.Casks {
		add(c.Name, c.InstalledVersions, c.CurrentVersion)
	}
	return updates, nil
}

func lines(s string) []string {
	var out []string
	sc := bufio.NewScanner(strings.NewReader(s))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		if t := strings.TrimSpace(sc.Text()); t != "" {
			out = append(out, t)
		}
	}
	return out
}
