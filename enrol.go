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

// ensureToken fills cfg.Token for a running agent from, in order: ORMO_TOKEN (or the
// legacy -token flag), the saved token, or by redeeming cfg.InstallCode once. A saved
// token beats the code, so a container that keeps ORMO_INSTALL_CODE in its environment
// doesn't try to spend it again on every restart.
func ensureToken(cfg *Config, client *http.Client) error {
	if strings.TrimSpace(cfg.Token) != "" {
		return nil
	}
	if tok := readSavedToken(cfg.StateDir); tok != "" {
		cfg.Token = tok
		return nil
	}
	if strings.TrimSpace(cfg.InstallCode) == "" {
		return errors.New("no token: set ORMO_INSTALL_CODE to enrol, or ORMO_TOKEN")
	}
	return enrol(cfg, client)
}

// reenrolIfRejected handles a heartbeat the server refused with 401: the saved token was
// rotated, or the machine was removed in Ormo. If the environment has an install code
// (a container), it redeems that code for a new token, so reconnecting a container is
// just pasting a new code into its settings, with no need to delete the saved token.
// It reports whether it tried; the caller tries once per start, since a code that's
// already been used won't work a second time.
func reenrolIfRejected(cfg *Config, client *http.Client, sendErr error) (bool, error) {
	var httpErr *ingestHTTPError
	if !errors.As(sendErr, &httpErr) || httpErr.Status != http.StatusUnauthorized {
		return false, nil
	}
	if strings.TrimSpace(cfg.InstallCode) == "" {
		return false, nil
	}
	return true, enrol(cfg, client)
}

// enrolForInstall gets the token a service install will run with and saves it in the
// state dir. Here a new install code (or token) wins over a saved one: reinstalling
// with a fresh code is how a machine's token is rotated.
func enrolForInstall(cfg *Config, client *http.Client) error {
	switch {
	case strings.TrimSpace(cfg.InstallCode) != "":
		return enrol(cfg, client)
	case strings.TrimSpace(cfg.Token) != "":
		if err := prepareStateDir(cfg.StateDir); err != nil {
			return err
		}
		if err := saveToken(cfg.StateDir, strings.TrimSpace(cfg.Token)); err != nil {
			return fmt.Errorf("couldn't save the token: %w", err)
		}
		return nil
	case readSavedToken(cfg.StateDir) != "":
		return nil
	default:
		return fmt.Errorf("no token: set ORMO_INSTALL_CODE (or ORMO_TOKEN) in the environment, or save one in %s", tokenPath(cfg.StateDir))
	}
}

// enrol redeems cfg.InstallCode and saves the token it gets back.
func enrol(cfg *Config, client *http.Client) error {
	if cfg.StateDir == "" {
		return errors.New("enrolling needs a state dir (ORMO_STATE_DIR), so the token survives restarts")
	}
	// Fail before spending the code if the token couldn't be saved afterwards.
	if err := prepareStateDir(cfg.StateDir); err != nil {
		return err
	}
	tok, err := redeemInstallCode(cfg, client)
	if err != nil {
		return err
	}
	if err := saveToken(cfg.StateDir, tok); err != nil {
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
