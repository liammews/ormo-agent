package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
)

const (
	whoamiUsage = "ormo whoami [--json]"
	logoutUsage = "ormo logout"
	openUsage   = "ormo open [machine] [--print]"
)

type summaryResponse struct {
	Workspace struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"workspace"`
	Machines struct {
		Total   int `json:"total"`
		Online  int `json:"online"`
		Offline int `json:"offline"`
		Pending int `json:"pending"`
	} `json:"machines"`
	Alerts struct {
		Last24h     int `json:"last24h"`
		Critical24h int `json:"critical24h"`
	} `json:"alerts"`
}

func showWhoami(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("ormo whoami", flag.ContinueOnError)
	asJSON := flags.Bool("json", false, "output JSON")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "Usage: "+whoamiUsage+"\nShow the signed-in workspace, API server and fleet counts.")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("usage: " + whoamiUsage)
	}

	source := "saved"
	if os.Getenv("ORMO_API_KEY") != "" {
		source = "env"
	}
	c, err := currentCredentials()
	if err != nil {
		return err
	}
	client, err := newAPI(c.APIURL)
	if err != nil {
		return err
	}

	var summary summaryResponse
	if _, err := client.statusGET(ctx, "/api/v1/summary", c.Key, &summary); err != nil {
		return err
	}
	if summary.Workspace.Name == "" {
		return errors.New("invalid workspace summary from server")
	}

	if *asJSON {
		payload := map[string]any{
			"workspace": summary.Workspace,
			"machines":  summary.Machines,
			"alerts":    summary.Alerts,
			"apiUrl":    client.base,
			"source":    source,
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		return writeFormattedJSON(out, raw, false)
	}

	authLabel := "saved login"
	if source == "env" {
		authLabel = "ORMO_API_KEY"
	}
	machinesLabel := fmt.Sprintf("%d total (%d online, %d offline, %d pending)",
		summary.Machines.Total, summary.Machines.Online, summary.Machines.Offline, summary.Machines.Pending)
	alertsLabel := fmt.Sprintf("%d in last 24h", summary.Alerts.Last24h)
	if summary.Alerts.Critical24h > 0 {
		alertsLabel += fmt.Sprintf(" (%d critical)", summary.Alerts.Critical24h)
	}

	table := newTable("FIELD", "VALUE")
	table.add("Workspace", summary.Workspace.Name)
	table.add("API server", client.base)
	table.add("Auth", authLabel)
	table.add("Machines", machinesLabel)
	table.add("Alerts", alertsLabel)
	return table.write(out)
}

func runLogout(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("ormo logout", flag.ContinueOnError)
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "Usage: "+logoutUsage+"\nRemove saved CLI credentials from this machine.")
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("usage: " + logoutUsage)
	}

	path, err := credentialsPath()
	if err != nil {
		return err
	}
	err = os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		if _, werr := fmt.Fprintln(out, "Not logged in."); werr != nil {
			return werr
		}
	} else if err != nil {
		return err
	} else {
		if _, werr := fmt.Fprintln(out, "Logged out. You can also revoke the key in Settings → API keys."); werr != nil {
			return werr
		}
	}
	if os.Getenv("ORMO_API_KEY") != "" {
		_, err := fmt.Fprintln(out, "Note: ORMO_API_KEY is still set in this shell.")
		return err
	}
	return nil
}

func dashboardBaseURL(apiBase string) (string, error) {
	if override := strings.TrimRight(strings.TrimSpace(os.Getenv("ORMO_WEB_URL")), "/"); override != "" {
		if !safeURL(override) {
			return "", errors.New("ORMO_WEB_URL must use HTTPS or loopback HTTP")
		}
		return override, nil
	}
	u, err := url.Parse(apiBase)
	if err != nil || u.Hostname() == "" {
		return "https://app.ormo.dev", nil
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case host == "ingest.ormo.dev":
		return "https://app.ormo.dev", nil
	case host == "ingest-staging.ormo.dev":
		return "https://staging.ormo.dev", nil
	case strings.HasPrefix(host, "ingest."):
		return "https://app." + strings.TrimPrefix(host, "ingest."), nil
	case host == "localhost" || host == "127.0.0.1" || host == "::1":
		return "http://localhost:3100", nil
	default:
		return "https://app.ormo.dev", nil
	}
}

func runOpen(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("ormo open", flag.ContinueOnError)
	printOnly := flags.Bool("print", false, "print the URL without opening a browser")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "Usage: "+openUsage+"\nOpen the Ormo dashboard or a specific machine in your browser.")
		flags.PrintDefaults()
	}
	if err := flags.Parse(reorderArgs(args, nil)); err != nil {
		return err
	}
	if flags.NArg() > 1 || (flags.NArg() == 1 && strings.TrimSpace(flags.Arg(0)) == "") {
		return errors.New("usage: " + openUsage)
	}

	c, err := currentCredentials()
	if err != nil {
		return err
	}
	client, err := newAPI(c.APIURL)
	if err != nil {
		return err
	}
	base, err := dashboardBaseURL(client.base)
	if err != nil {
		return err
	}

	target := base
	selector := strings.TrimSpace(flags.Arg(0))
	if selector != "" {
		var fleet struct{ Machines []machine }
		if _, err := client.statusGET(ctx, "/api/v1/machines", c.Key, &fleet); err != nil {
			return err
		}
		if fleet.Machines == nil {
			return errors.New("invalid machine list from server")
		}
		id, err := resolveMachine(fleet.Machines, selector)
		if err != nil {
			return err
		}
		target = base + "/machines/" + url.PathEscape(id)
	}

	if _, err := fmt.Fprintln(out, target); err != nil {
		return err
	}
	if !*printOnly {
		openBrowser(target)
	}
	return nil
}
