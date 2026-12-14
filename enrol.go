package main

// Self-enrolment, for installs that aren't the shell script (the Docker image, mainly).
//
// Given an install code and a state directory, the agent redeems the code on first
// start and keeps the token it gets back in <state>/token (mode 0600). Later starts
// read the token from there, so the one-time code is never needed again.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const tokenFileName = "token"

// reportedHostname is the name shown in Ormo. ORMO_HOSTNAME wins; otherwise the
// kernel's hostname (run containers with `uts: host` so this is the host's name).
func reportedHostname() string {
	if v := strings.TrimSpace(os.Getenv("ORMO_HOSTNAME")); v != "" {
		return v
	}
	if h, err := os.Hostname(); err == nil && strings.TrimSpace(h) != "" {
		return h
	}
	return "unknown-host"
}

// redeemURL turns the ingest endpoint (https://host/v1/ingest) into the enrolment URL.
func redeemURL(endpoint string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("invalid endpoint %q", endpoint)
	}
	u.Path = strings.TrimSuffix(strings.TrimRight(u.Path, "/"), "/v1/ingest") + "/v1/install/redeem"
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// ensureToken fills cfg.Token from, in order: the flag/env, the saved token, or by
// redeeming cfg.InstallCode. Returns an error that explains what to do next.
func ensureToken(cfg *Config, client *http.Client) error {
	if strings.TrimSpace(cfg.Token) != "" {
		return nil
	}
	tokenPath := ""
	if cfg.StateDir != "" {
		tokenPath = filepath.Join(cfg.StateDir, tokenFileName)
		if raw, err := os.ReadFile(tokenPath); err == nil {
			if tok := strings.TrimSpace(string(raw)); tok != "" {
				cfg.Token = tok
				return nil
			}
		}
	}
	if strings.TrimSpace(cfg.InstallCode) == "" {
		return errors.New("no token: set ORMO_TOKEN, or ORMO_INSTALL_CODE (with ORMO_STATE_DIR) to enrol")
	}
	if tokenPath == "" {
		return errors.New("ORMO_INSTALL_CODE needs ORMO_STATE_DIR, so the token survives restarts")
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return fmt.Errorf("can't create state dir %s: %w", cfg.StateDir, err)
	}
	// Fail before spending the code if the token couldn't be saved afterwards.
	probe := filepath.Join(cfg.StateDir, ".write-test")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		return fmt.Errorf("state dir %s isn't writable: %w", cfg.StateDir, err)
	}
	_ = os.Remove(probe)

	tok, err := redeemInstallCode(cfg, client)
	if err != nil {
		return err
	}
	tmp := tokenPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(tok+"\n"), 0o600); err != nil {
		return fmt.Errorf("enrolled, but couldn't save the token: %w", err)
	}
	if err := os.Rename(tmp, tokenPath); err != nil {
		return fmt.Errorf("enrolled, but couldn't save the token: %w", err)
	}
	cfg.Token = tok
	return nil
}

type redeemRequest struct {
	Code         string `json:"code"`
	Hostname     string `json:"hostname"`
	Name         string `json:"name,omitempty"`
	OS           string `json:"os"`
	Platform     string `json:"platform,omitempty"`
	Arch         string `json:"arch"`
	AgentVersion string `json:"agentVersion"`
}

func redeemInstallCode(cfg *Config, client *http.Client) (string, error) {
	target, err := redeemURL(cfg.Endpoint)
	if err != nil {
		return "", err
	}
	body, _ := json.Marshal(redeemRequest{
		Code:         strings.TrimSpace(cfg.InstallCode),
		Hostname:     reportedHostname(),
		Name:         strings.TrimSpace(cfg.Name),
		OS:           runtime.GOOS,
		Platform:     platformLabel(),
		Arch:         runtime.GOARCH,
		AgentVersion: AgentVersion,
	})
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := client.Post(target, "application/json", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("couldn't reach Ormo to enrol: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))

	var out struct {
		Token string `json:"token"`
		Error string `json:"error"`
	}
	_ = json.Unmarshal(raw, &out)
	if resp.StatusCode == http.StatusUnauthorized {
		return "", errors.New("the install code is invalid, expired or already used; create a new one in Ormo → Add machine")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || out.Token == "" {
		msg := out.Error
		if msg == "" {
			msg = resp.Status
		}
		return "", fmt.Errorf("enrolment failed: %s", msg)
	}
	return out.Token, nil
}
