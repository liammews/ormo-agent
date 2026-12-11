package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode"
)

const loginUsage = "ormo login [--no-browser] [--key KEY | --key -]"
const help = "Usage:\n  " +
	loginUsage + "\n  " +
	statusUsage + "\n  " +
	alertsUsage + "\n  " +
	containersUsage + "\n  " +
	openUsage + "\n  " +
	whoamiUsage + "\n  " +
	logoutUsage + "\n\nSet ORMO_API_URL to use another ingest server."
const defaultAPIURL = "https://ingest.ormo.dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if len(os.Args) < 2 || os.Args[1] == "--help" || os.Args[1] == "-h" {
		fmt.Println(help)
		return
	}
	var err error
	switch os.Args[1] {
	case "login":
		err = login(ctx, os.Args[2:])
	case "status":
		err = showStatus(ctx, os.Args[2:], os.Stdout)
	case "alerts":
		err = showAlerts(ctx, os.Args[2:], os.Stdout)
	case "containers":
		err = showContainers(ctx, os.Args[2:], os.Stdout)
	case "open":
		err = runOpen(ctx, os.Args[2:], os.Stdout)
	case "whoami":
		err = showWhoami(ctx, os.Args[2:], os.Stdout)
	case "logout":
		err = runLogout(os.Args[2:], os.Stdout)
	default:
		fmt.Fprintln(os.Stderr, help)
		os.Exit(2)
	}
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, "ormo:", err)
		os.Exit(1)
	}
}

type credentials struct {
	APIURL string `json:"api_url"`
	Key    string `json:"api_key"`
}

func login(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("ormo login", flag.ContinueOnError)
	noBrowser := flags.Bool("no-browser", false, "print the approval URL without opening a browser")
	key := flags.String("key", "", "use an existing workspace API key (use - to read stdin)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("usage: " + loginUsage)
	}
	client, err := newAPI(os.Getenv("ORMO_API_URL"))
	if err != nil {
		return err
	}
	if *key == "-" {
		input, err := bufio.NewReader(io.LimitReader(os.Stdin, 4096)).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		*key = strings.TrimSpace(input)
		if *key == "" {
			return errors.New("expected a workspace API key on stdin")
		}
	}
	envOnly := *key == "" && os.Getenv("ORMO_API_KEY") != ""
	if envOnly {
		*key = os.Getenv("ORMO_API_KEY")
	}
	var workspace string
	if *key != "" {
		workspace, err = client.verifyKey(ctx, *key)
	} else {
		*key, workspace, err = client.deviceLogin(ctx, *noBrowser)
	}
	if err != nil {
		return err
	}
	if !envOnly {
		if err := save(credentials{APIURL: client.base, Key: *key}); err != nil {
			return fmt.Errorf("couldn't save credentials (manage keys in Settings → API keys): %w", err)
		}
	}
	fmt.Printf("Logged in to %s.\n", terminalText(workspace))
	return nil
}

func terminalText(value string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, value)
}

func safeURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	return u.Scheme == "https" || (u.Scheme == "http" && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()))
}

type api struct {
	base string
	http *http.Client
}

func newAPI(base string) (api, error) {
	base = strings.TrimRight(base, "/")
	if base == "" {
		base = defaultAPIURL
	}
	if !safeURL(base) {
		return api{}, errors.New("API URL must use HTTPS or loopback HTTP")
	}
	return api{base: base, http: &http.Client{
		Timeout:       15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

type reply struct {
	Error      string `json:"error"`
	DeviceCode string `json:"device_code"`
	UserCode   string `json:"user_code"`
	URL        string `json:"verification_uri"`
	Expires    int    `json:"expires_in"`
	Interval   int    `json:"interval"`
	Token      string `json:"access_token"`
	Workspace  string `json:"workspace"`
}

func (a api) post(ctx context.Context, path string, form url.Values) (reply, error) {
	var r reply
	form.Set("client_id", "ormo-cli")
	req, err := http.NewRequestWithContext(ctx, "POST", a.base+path, strings.NewReader(form.Encode()))
	if err != nil {
		return r, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := a.http.Do(req)
	if err != nil {
		return r, err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16384)).Decode(&r); err != nil {
		return r, fmt.Errorf("unexpected login response (HTTP %d)", resp.StatusCode)
	}
	if resp.StatusCode != 200 && !(resp.StatusCode == 400 && r.Error != "") {
		if r.Error == "device_login_unavailable" {
			return r, errors.New("browser login requires an ingest server configured with Supabase and Postgres")
		}
		return r, fmt.Errorf("login request failed (HTTP %d)", resp.StatusCode)
	}
	return r, nil
}

var hostChars = regexp.MustCompile("[^A-Za-z0-9._-]")
var userCode = regexp.MustCompile("^[A-HJ-NP-Z2-9]{5}-[A-HJ-NP-Z2-9]{5}$")

func (a api) deviceLogin(ctx context.Context, noBrowser bool) (string, string, error) {
	host, _ := os.Hostname()
	host = hostChars.ReplaceAllString(host, "-")
	start, err := a.post(ctx, "/oauth/device", url.Values{"device_name": {host[:min(len(host), 48)]}})
	if err != nil {
		return "", "", err
	}
	if !userCode.MatchString(start.UserCode) || !safeURL(start.URL) || start.DeviceCode == "" ||
		start.Expires < 1 || start.Expires > 3600 || start.Interval < 1 || start.Interval > start.Expires {
		return "", "", errors.New("invalid device login response")
	}
	fmt.Printf("Open %s and enter %s\n", start.URL, start.UserCode)
	if !noBrowser {
		openBrowser(start.URL)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(start.Expires)*time.Second)
	defer cancel()
	interval := time.Duration(start.Interval) * time.Second
	for {
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return "", "", errors.New("login code expired; run ormo login again")
			}
			return "", "", ctx.Err()
		case <-time.After(interval):
		}
		r, err := a.post(ctx, "/oauth/token", url.Values{
			"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}, "device_code": {start.DeviceCode},
		})
		if err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() && ctx.Err() == nil {
				interval = min(interval*2, time.Minute)
				continue
			}
			return "", "", err
		}
		switch r.Error {
		case "authorization_pending":
		case "slow_down":
			interval += 5 * time.Second
		case "access_denied":
			return "", "", errors.New("login denied")
		case "expired_token":
			return "", "", errors.New("login code expired or already used; run ormo login again")
		case "":
			if strings.HasPrefix(r.Token, "ormo_sk_") && r.Workspace != "" {
				return r.Token, r.Workspace, nil
			}
			fallthrough
		default:
			return "", "", errors.New("unexpected token response")
		}
	}
}

func openBrowser(target string) {
	command := "xdg-open"
	if runtime.GOOS == "darwin" {
		command = "open"
	}
	cmd := exec.Command(command, target)
	if cmd.Start() == nil {
		go func() { _ = cmd.Wait() }()
	}
}

func (a api) get(ctx context.Context, path, key string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	return a.http.Do(req)
}

func (a api) verifyKey(ctx context.Context, key string) (string, error) {
	resp, err := a.get(ctx, "/api/v1/summary", key)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 {
		return "", errors.New("invalid or revoked workspace API key")
	}
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("couldn't verify API key (HTTP %d)", resp.StatusCode)
	}
	var summary struct{ Workspace struct{ Name string } }
	if err := json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&summary); err != nil || summary.Workspace.Name == "" {
		return "", errors.New("invalid workspace summary")
	}
	return summary.Workspace.Name, nil
}

func credentialsPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "ormo", "credentials.json"), nil
}

func save(c credentials) error {
	path, err := credentialsPath()
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".credentials-*") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(c)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
