package main

// Where the agent keeps its token and device ID. The token lives in a file only the
// agent's own user can read, never in the service definition or on the command line,
// where other users could see it (plists, systemd units and `ps` are world-readable).

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// defaultStateDir is the state directory when -state-dir isn't given:
//
//	Linux, root:  /var/lib/ormo-agent
//	Linux, user:  $XDG_CONFIG_HOME/ormo-agent (~/.config/ormo-agent)
//	macOS, root:  /Library/Application Support/ormo-agent
//	macOS, user:  ~/Library/Application Support/ormo-agent
//	Windows:      %ProgramData%\ormo-agent (SYSTEM and Administrators only)
//
// Not "ormo": that's the CLI's config folder (and macOS ignores case).
func defaultStateDir() string {
	return stateDirFor(runtime.GOOS, os.Geteuid() == 0, os.Getenv)
}

func stateDirFor(goos string, root bool, getenv func(string) string) string {
	home := getenv("HOME")
	switch goos {
	case "windows":
		base := getenv("ProgramData")
		if base == "" {
			base = `C:\ProgramData`
		}
		return filepath.Join(base, "ormo-agent")
	case "darwin":
		if root || home == "" {
			return "/Library/Application Support/ormo-agent"
		}
		return filepath.Join(home, "Library", "Application Support", "ormo-agent")
	default:
		if root || home == "" {
			return "/var/lib/ormo-agent"
		}
		if xdg := getenv("XDG_CONFIG_HOME"); xdg != "" {
			return filepath.Join(xdg, "ormo-agent")
		}
		return filepath.Join(home, ".config", "ormo-agent")
	}
}

// prepareStateDir creates the directory (if needed), makes it private to the agent's
// user when it's the agent's to change, and checks a file can be written there.
func prepareStateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("can't create state dir %s: %w", dir, err)
	}
	if runtime.GOOS == "windows" {
		// Drop inherited ACLs (ProgramData lets Users read); keep SYSTEM and Administrators.
		if out, err := exec.Command("icacls", dir, "/inheritance:r",
			"/grant:r", "*S-1-5-18:(OI)(CI)F", "*S-1-5-32-544:(OI)(CI)F").CombinedOutput(); err != nil {
			return fmt.Errorf("can't restrict access to %s: %v: %s", dir, err, out)
		}
	} else if err := os.Chmod(dir, 0o700); err != nil && !errors.Is(err, os.ErrPermission) {
		// Not allowed means the folder belongs to another user, such as the appdata
		// folder Unraid creates for a container (nobody:users, 0777). Carry on: the
		// token and device ID files are created 0600 by the agent's own user, so they
		// stay private either way.
		return fmt.Errorf("can't restrict access to %s: %w", dir, err)
	}
	probe := filepath.Join(dir, ".write-test")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		return fmt.Errorf("state dir %s isn't writable: %w", dir, err)
	}
	_ = os.Remove(probe)
	return nil
}

func tokenPath(stateDir string) string { return filepath.Join(stateDir, tokenFileName) }

// readSavedToken returns the token in <state>/token, or "".
func readSavedToken(stateDir string) string {
	if stateDir == "" {
		return ""
	}
	raw, err := os.ReadFile(tokenPath(stateDir))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// saveToken writes <state>/token with mode 0600, replacing any older token atomically.
func saveToken(stateDir, token string) error {
	path := tokenPath(stateDir)
	tmp := path + ".tmp"
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(token + "\n"); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}
