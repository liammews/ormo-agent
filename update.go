package main

// `ormo-agent update`: replace this binary with the release the Ormo server hands out,
// then restart the service.
//
// Someone runs it on the machine; the agent never updates itself because a server said
// so. The server picks the version and the SHA-256 the download has to match, which is
// the same trust as its install script, so this adds nothing a server could do before.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	endpointFileName = "endpoint"
	// startedFileName holds the version of the agent that last started, written as the
	// service starts. Every version has to keep writing it: it's how an update knows
	// the new version came up.
	startedFileName = "started"
	// deliveredFileName holds the version of the agent that last delivered its first
	// heartbeat since starting. An update counts the new version as working only once
	// this names it: a process that starts and then hangs is no better than none.
	deliveredFileName = "delivered"
	// Far bigger than the agent (about 10 MB), so a broken server can't fill the disk.
	maxBinaryBytes = 200 << 20
)

// releaseInfo is what GET /v1/agent/release returns.
type releaseInfo struct {
	Version string                  `json:"version"`
	Assets  map[string]releaseAsset `json:"assets"`
}

type releaseAsset struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// updater holds what an update touches, so tests can swap the parts that need a real
// service manager.
type updater struct {
	client  *http.Client
	out     io.Writer
	exe     string // the binary to replace, symlinks resolved
	goos    string // also picks how the binary is swapped: Windows can't replace a running one
	goarch  string
	current string
	// restart restarts the installed service; errNoService if there isn't one.
	restart func() error
	// healthy reports whether the given version has delivered a heartbeat since the
	// time given.
	healthy func(version string, since time.Time) bool
	// wait is how long the new version has to deliver its first heartbeat.
	wait time.Duration
}

var errNoService = errors.New("no ormo-agent service installed")

// runUpdate is `ormo-agent update`.
func runUpdate(cfg Config) error {
	if inContainer() {
		return errors.New("this agent runs in a container, which can't replace its own image. " +
			"Update the container instead: Ormo → Settings → this machine → Update shows how")
	}
	endpoint, err := updateEndpoint(cfg)
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("can't find this program's path: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	svc, err := newAgentService(cfg)
	if err != nil {
		return err
	}
	reportUnitRepair(svc)
	u := updater{
		client:  &http.Client{Timeout: 5 * time.Minute},
		out:     os.Stdout,
		exe:     exe,
		goos:    runtime.GOOS,
		goarch:  runtime.GOARCH,
		current: AgentVersion,
		restart: func() error { return restartService(svc) },
		healthy: func(version string, since time.Time) bool {
			return markedSince(cfg.StateDir, deliveredFileName, version, since)
		},
		wait: 60 * time.Second,
	}
	return u.run(endpoint)
}

func (u updater) run(endpoint string) error {
	rel, err := u.fetchRelease(endpoint)
	if err != nil {
		return err
	}
	if !versionNewer(rel.Version, u.current) {
		fmt.Fprintf(u.out, "ormo-agent is up to date (v%s).\n", u.current)
		return nil
	}
	name := fmt.Sprintf("ormo-agent-%s-%s", u.goos, u.goarch)
	if u.goos == "windows" {
		name += ".exe"
	}
	asset, ok := rel.Assets[name]
	if !ok || asset.URL == "" {
		return fmt.Errorf("Ormo has no v%s build for %s/%s", rel.Version, u.goos, u.goarch)
	}
	want := strings.ToLower(strings.TrimSpace(asset.SHA256))
	if !sha256Hex.MatchString(want) {
		return fmt.Errorf("Ormo sent an invalid checksum for %s", name)
	}

	fmt.Fprintf(u.out, "Downloading ormo-agent v%s...\n", rel.Version)
	tmp, err := u.download(asset.URL, want, filepath.Dir(u.exe), u.goos == "windows")
	if err != nil {
		return err
	}
	defer os.Remove(tmp) // gone already once it's been renamed into place
	fmt.Fprintln(u.out, "Checksum verified.")

	if err := checkVersion(tmp, rel.Version); err != nil {
		return err
	}

	prev := u.exe + ".previous"
	byRename := u.goos == "windows"
	haveBackup, err := swapIn(u.exe, tmp, prev, byRename)
	if err != nil {
		return err
	}

	restartedAt := time.Now()
	fmt.Fprintf(u.out, "Restarting the service and waiting for v%s to deliver a heartbeat...\n", rel.Version)
	err = u.restart()
	switch {
	case errors.Is(err, errNoService):
		fmt.Fprintf(u.out, "Updated ormo-agent v%s → v%s. No service is installed, so restart the agent yourself.\n",
			u.current, rel.Version)
		return nil
	case err == nil && u.cameUp(rel.Version, restartedAt):
		fmt.Fprintf(u.out, "Updated ormo-agent v%s → v%s and restarted it. Ormo shows the new version at its next check-in.\n",
			u.current, rel.Version)
		return nil
	}
	if err == nil {
		err = fmt.Errorf("didn't deliver a heartbeat within %s", u.wait)
	} else {
		err = fmt.Errorf("couldn't be restarted (%v)", err)
	}
	if !haveBackup {
		return fmt.Errorf("v%s is installed but %v, and there's no copy of v%s to go back to", rel.Version, err, u.current)
	}
	if rerr := swapBack(u.exe, prev, byRename); rerr != nil {
		return fmt.Errorf("v%s is installed but %v, and putting v%s back failed: %v", rel.Version, err, u.current, rerr)
	}
	if rerr := u.restart(); rerr != nil && !errors.Is(rerr, errNoService) {
		return fmt.Errorf("v%s %v; v%s is back in place but didn't restart: %v", rel.Version, err, u.current, rerr)
	}
	return fmt.Errorf("v%s %v, so v%s is back in place and running", rel.Version, err, u.current)
}

// swapIn puts the new binary (tmp) at exe and keeps the old one at prev, reporting
// whether it did keep it. On an error nothing has changed.
func swapIn(exe, tmp, prev string, byRename bool) (bool, error) {
	_ = os.Remove(prev)
	if !byRename {
		// A hard link keeps the old binary while the new one is renamed over its name,
		// so there's never a moment with no ormo-agent at the path the service starts.
		haveBackup := os.Link(exe, prev) == nil
		if err := os.Rename(tmp, exe); err != nil {
			if haveBackup {
				_ = os.Remove(prev)
			}
			return false, fmt.Errorf("can't replace %s: %w", exe, err)
		}
		return haveBackup, nil
	}
	// Windows won't overwrite a running program's file, but it will rename it.
	if err := os.Rename(exe, prev); err != nil {
		return false, fmt.Errorf("can't move %s aside: %w", exe, err)
	}
	if err := os.Rename(tmp, exe); err != nil {
		_ = os.Rename(prev, exe)
		return false, fmt.Errorf("can't replace %s: %w", exe, err)
	}
	return true, nil
}

// swapBack puts the old binary (prev) back at exe.
func swapBack(exe, prev string, byRename bool) error {
	if !byRename {
		return os.Rename(prev, exe)
	}
	failed := exe + ".failed"
	_ = os.Remove(failed)
	if err := os.Rename(exe, failed); err != nil {
		return err
	}
	if err := os.Rename(prev, exe); err != nil {
		_ = os.Rename(failed, exe)
		return err
	}
	_ = os.Remove(failed) // fails while it's still running; the next update clears it
	return nil
}

// elevateHint says how to run the command with the rights the agent was installed with.
func elevateHint(goos string) string {
	if goos == "windows" {
		return "Run it in PowerShell opened as Administrator"
	}
	return "Run it as the user that installed the agent (with sudo if you installed it with sudo)"
}

// cameUp waits for the new version to deliver a heartbeat.
func (u updater) cameUp(version string, since time.Time) bool {
	deadline := time.Now().Add(u.wait)
	for {
		if u.healthy(version, since) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// markStarted records that this version started. Updaters before 0.9.2 wait on it.
// Best effort, like saveEndpoint.
func markStarted(stateDir string) { markVersion(stateDir, startedFileName) }

// markDelivered records that this version delivered a heartbeat, for an update
// waiting on it.
func markDelivered(stateDir string) { markVersion(stateDir, deliveredFileName) }

func markVersion(stateDir, name string) {
	if stateDir == "" {
		return
	}
	path := filepath.Join(stateDir, name)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(AgentVersion+"\n"), 0o600); err != nil {
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
	}
}

// markedSince reports whether the named file was written for version since the time given.
func markedSince(stateDir, name, version string, since time.Time) bool {
	path := filepath.Join(stateDir, name)
	info, err := os.Stat(path)
	if err != nil || info.ModTime().Before(since.Add(-time.Second)) {
		return false
	}
	raw, err := os.ReadFile(path)
	return err == nil && strings.TrimSpace(string(raw)) == version
}

func (u updater) fetchRelease(endpoint string) (releaseInfo, error) {
	target, err := releaseURL(endpoint)
	if err != nil {
		return releaseInfo{}, err
	}
	resp, err := u.client.Get(target)
	if err != nil {
		return releaseInfo{}, fmt.Errorf("can't reach Ormo: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return releaseInfo{}, fmt.Errorf("Ormo answered %s at %s", resp.Status, target)
	}
	var rel releaseInfo
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&rel); err != nil {
		return releaseInfo{}, fmt.Errorf("can't read Ormo's release info: %w", err)
	}
	if _, ok := parseVersion(rel.Version); !ok {
		return releaseInfo{}, fmt.Errorf("Ormo sent an invalid version %q", rel.Version)
	}
	return rel, nil
}

// download saves the asset in dir (next to the binary, so the swap is a rename on one
// filesystem) and returns its path once its SHA-256 matches.
func (u updater) download(assetURL, wantSHA, dir string, exeSuffix bool) (string, error) {
	// Windows only runs a program whose name ends in .exe.
	pattern := ".ormo-agent-update-*"
	if exeSuffix {
		pattern += ".exe"
	}
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return "", fmt.Errorf("can't write to %s. %s", dir, elevateHint(u.goos))
		}
		return "", fmt.Errorf("can't write to %s: %w", dir, err)
	}
	path := f.Name()
	fail := func(err error) (string, error) {
		f.Close()
		os.Remove(path)
		return "", err
	}
	resp, err := u.client.Get(assetURL)
	if err != nil {
		return fail(fmt.Errorf("download failed: %w", err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fail(fmt.Errorf("download failed: %s", resp.Status))
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, maxBinaryBytes+1))
	if err != nil {
		return fail(fmt.Errorf("download failed: %w", err))
	}
	if n > maxBinaryBytes {
		return fail(errors.New("download is far bigger than the agent, so it was thrown away"))
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != wantSHA {
		return fail(fmt.Errorf("checksum mismatch: expected %s, got %s. Nothing was changed", wantSHA, got))
	}
	if err := f.Chmod(0o755); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return "", err
	}
	return path, nil
}

// checkVersion runs the new binary once, so one that can't start here (wrong build, a
// broken file) is never swapped in.
func checkVersion(path, want string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil {
		return fmt.Errorf("the new version didn't run here (%v). Nothing was changed", err)
	}
	if got := strings.TrimSpace(string(out)); got != "ormo-agent "+want {
		return fmt.Errorf("the download says it's %q, not v%s. Nothing was changed", got, want)
	}
	return nil
}

// releaseURL turns the ingest endpoint (https://host/v1/ingest) into the release URL.
func releaseURL(endpoint string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("invalid endpoint %q", endpoint)
	}
	u.Path = strings.TrimSuffix(strings.TrimRight(u.Path, "/"), "/v1/ingest") + "/v1/agent/release"
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// updateEndpoint is the Ormo server to ask: -endpoint or ORMO_ENDPOINT if given,
// otherwise the one the installed agent saved in its state dir.
func updateEndpoint(cfg Config) (string, error) {
	if cfg.EndpointSet {
		return cfg.Endpoint, nil
	}
	if saved := readSavedEndpoint(cfg.StateDir); saved != "" {
		return saved, nil
	}
	return "", fmt.Errorf("can't tell which Ormo server this agent uses (nothing saved in %s). "+
		"%s, or pass --endpoint https://your-ormo-server",
		cfg.StateDir, elevateHint(runtime.GOOS))
}

func readSavedEndpoint(stateDir string) string {
	if stateDir == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, endpointFileName))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// saveEndpoint records the server this agent reports to, for `ormo-agent update`.
// Best effort: an agent that can't write it still runs.
func saveEndpoint(stateDir, endpoint string) {
	endpoint = strings.TrimSpace(endpoint)
	if stateDir == "" || endpoint == "" || readSavedEndpoint(stateDir) == endpoint {
		return
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return
	}
	path := filepath.Join(stateDir, endpointFileName)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(endpoint+"\n"), 0o600); err != nil {
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
	}
}

// versionNewer reports whether a is a later version than b ("0.7.0" > "0.6.3").
// Anything that doesn't parse is never newer, so a bad reply can't cause a downgrade.
func versionNewer(a, b string) bool {
	va, ok := parseVersion(a)
	if !ok {
		return false
	}
	vb, ok := parseVersion(b)
	if !ok {
		return true
	}
	for i := range va {
		if va[i] != vb[i] {
			return va[i] > vb[i]
		}
	}
	return false
}

func parseVersion(v string) ([3]int, bool) {
	var out [3]int
	parts := strings.Split(strings.TrimPrefix(strings.TrimSpace(v), "v"), ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// inContainer: Docker and Podman both leave a marker file at the root.
func inContainer() bool {
	for _, marker := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(marker); err == nil {
			return true
		}
	}
	return false
}
