package main

import (
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/host"
)

const (
	defaultHeartbeatInterval = 5 * time.Second
	minHeartbeatInterval     = 5 * time.Second
	maxServerInterval        = 60 * time.Second
)

func clampInterval(d time.Duration) time.Duration {
	if d < minHeartbeatInterval {
		return minHeartbeatInterval
	}
	return d
}

func resolveServerInterval(configured, current time.Duration, serverSec int) (time.Duration, bool) {
	if serverSec <= 0 {
		return current, false
	}
	floor := clampInterval(time.Duration(serverSec) * time.Second)
	if floor > maxServerInterval {
		floor = maxServerInterval
	}
	next := clampInterval(configured)
	if floor > next {
		next = floor
	}
	if next == current {
		return current, false
	}
	return next, true
}

func loadConfig() Config {
	defaultEndpoint := envOr("ORMO_ENDPOINT", "http://localhost:4000/v1/ingest")
	defaultToken := envOr("ORMO_TOKEN", "")
	defaultDeviceID := envOr("ORMO_DEVICE_ID", "")
	defaultInterval := parseDurationEnv("ORMO_INTERVAL", defaultHeartbeatInterval)
	defaultTopProcs := parseIntEnv("ORMO_TOP_PROCS", 8)
	defaultNoChecks := strings.EqualFold(envOr("ORMO_NO_CHECKS", ""), "true") || envOr("ORMO_NO_CHECKS", "") == "1"

	var cfg Config
	flag.StringVar(&cfg.Endpoint, "endpoint", defaultEndpoint, "Ingest HTTP(S) endpoint URL")
	flag.StringVar(&cfg.Token, "token", defaultToken, "Agent token (deprecated: visible in ps; use ORMO_TOKEN or the token file in -state-dir)")
	flag.StringVar(&cfg.DeviceID, "device-id", defaultDeviceID, "Override stable device identifier")
	flag.DurationVar(&cfg.Interval, "interval", defaultInterval, "Heartbeat collection interval (e.g. 5s, 10s; minimum 5s)")
	flag.IntVar(&cfg.TopProcesses, "top-procs", defaultTopProcs, "Number of top processes to report")
	flag.StringVar(&cfg.ServiceAction, "service", "", "Service control action: install, uninstall, start, stop, restart")
	flag.BoolVar(&cfg.Once, "once", false, "Collect and send a single heartbeat then exit")
	flag.BoolVar(&cfg.NoChecks, "no-checks", defaultNoChecks, "Disable running workspace-assigned uptime checks from this machine")
	flag.StringVar(&cfg.InstallCode, "install-code", envOr("ORMO_INSTALL_CODE", ""), "One-time install code to enrol with (prefer ORMO_INSTALL_CODE)")
	flag.StringVar(&cfg.StateDir, "state-dir", envOr("ORMO_STATE_DIR", defaultStateDir()), "Directory for the saved token and device ID")
	flag.BoolVar(&cfg.Enrol, "enrol", false, "Redeem the install code, save the token in -state-dir, then exit")
	flag.StringVar(&cfg.Name, "name", envOr("ORMO_NAME", ""), "Machine name to enrol with (defaults to the hostname)")
	flag.BoolVar(&cfg.Version, "version", false, "Print the version and exit")
	flag.Usage = usage
	// `ormo-agent update [flags]`: the one subcommand.
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "update" {
		cfg.Update = true
		args = args[1:]
	}
	_ = flag.CommandLine.Parse(args) // ExitOnError: a bad flag exits here
	if flag.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "ormo-agent: unexpected argument %q\n", flag.Arg(0))
		flag.Usage()
		os.Exit(2)
	}
	cfg.EndpointSet = envOr("ORMO_ENDPOINT", "") != ""
	flag.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "token":
			cfg.TokenOnCommandLine = true
		case "endpoint":
			cfg.EndpointSet = true
		}
	})

	// Run by hand with no server given: use the one the installed agent saved.
	if !cfg.EndpointSet {
		if saved := readSavedEndpoint(cfg.StateDir); saved != "" {
			cfg.Endpoint = saved
		}
	}
	cfg.Endpoint = normalizeEndpoint(cfg.Endpoint)
	cfg.Interval = clampInterval(cfg.Interval)
	if cfg.TopProcesses < 0 {
		cfg.TopProcesses = 0
	}
	if cfg.TopProcesses > 25 {
		cfg.TopProcesses = 25
	}
	// update and -version don't report anything, so they leave the state dir alone.
	if strings.TrimSpace(cfg.DeviceID) == "" && !cfg.Update && !cfg.Version {
		cfg.DeviceID = stableDeviceID(cfg.StateDir)
	}

	return cfg
}

// stableDeviceID derives the device ID, and with a state dir keeps the first one it
// derived. In a container the host ID can fall back to the boot ID, which changes on
// every reboot; the saved copy keeps the machine's ID steady.
func stableDeviceID(stateDir string) string {
	if stateDir == "" {
		return deriveDeviceID()
	}
	path := filepath.Join(stateDir, "device-id")
	if raw, err := os.ReadFile(path); err == nil {
		if id := strings.TrimSpace(string(raw)); id != "" {
			return id
		}
	}
	id := deriveDeviceID()
	if err := os.MkdirAll(stateDir, 0o700); err == nil {
		_ = os.WriteFile(path, []byte(id+"\n"), 0o600)
	}
	return id
}

func deriveDeviceID() string {
	hostname := reportedHostname()
	hostID, err := host.HostID()
	seed := hostname + ":" + runtime.GOOS + ":" + runtime.GOARCH
	if err == nil && strings.TrimSpace(hostID) != "" {
		seed = hostID + ":" + runtime.GOOS + ":" + runtime.GOARCH
	}
	sum := sha256.Sum256([]byte(seed))
	slug := sanitizeSlug(hostname)
	return slug + "-" + hex.EncodeToString(sum[:4])
}

func sanitizeSlug(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else if r == '.' || r == '_' || r == ' ' {
			b.WriteRune('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "node"
	}
	if len(out) > 32 {
		return out[:32]
	}
	return out
}

// normalizeEndpoint accepts the server's address on its own (https://ormo.example)
// as well as the full ingest URL, so a setup screen can ask for just the address.
func normalizeEndpoint(raw string) string {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return raw
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/v1/ingest"
		return u.String()
	}
	return raw
}

func usage() {
	out := flag.CommandLine.Output()
	fmt.Fprintf(out, "Usage:\n  ormo-agent [flags]          run the agent\n  ormo-agent update [flags]   update to the release your Ormo server offers, then restart the service\n\nFlags:\n")
	flag.PrintDefaults()
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func parseDurationEnv(key string, fallback time.Duration) time.Duration {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return fallback
}

func parseIntEnv(key string, fallback int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}
