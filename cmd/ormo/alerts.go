package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const alertsUsage = "ormo alerts [machine] [--limit N] [--json]"

type alertItem struct {
	ID          string     `json:"id"`
	DeviceID    string     `json:"deviceId"`
	Hostname    string     `json:"hostname"`
	MachineName string     `json:"machineName"`
	Kind        string     `json:"kind"`
	Severity    string     `json:"severity"`
	Message     string     `json:"message"`
	CreatedAt   *time.Time `json:"createdAt"`
}

func showAlerts(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("ormo alerts", flag.ContinueOnError)
	limit := flags.Int("limit", 20, "maximum number of alerts to show (1-100)")
	asJSON := flags.Bool("json", false, "output JSON")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "Usage: "+alertsUsage+"\nShow recent alerts across the workspace or for one machine.")
		flags.PrintDefaults()
	}
	if err := flags.Parse(reorderArgs(args, map[string]bool{"limit": true})); err != nil {
		return err
	}
	if flags.NArg() > 1 || (flags.NArg() == 1 && strings.TrimSpace(flags.Arg(0)) == "") {
		return errors.New("usage: " + alertsUsage)
	}
	if *limit < 1 || *limit > 100 {
		return errors.New("limit must be between 1 and 100")
	}

	c, err := currentCredentials()
	if err != nil {
		return err
	}
	client, err := newAPI(c.APIURL)
	if err != nil {
		return err
	}

	query := url.Values{"limit": {strconv.Itoa(*limit)}}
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
		query.Set("machine", id)
	}

	var resp struct {
		Alerts []alertItem `json:"alerts"`
	}
	raw, err := client.statusGET(ctx, "/api/v1/alerts?"+query.Encode(), c.Key, &resp)
	if err != nil {
		return err
	}
	if resp.Alerts == nil {
		return errors.New("invalid alerts response from server")
	}
	if *asJSON {
		return writeFormattedJSON(out, raw, false)
	}
	if len(resp.Alerts) == 0 {
		if selector != "" {
			_, err := fmt.Fprintf(out, "No recent alerts for %s.\n", terminalText(selector))
			return err
		}
		_, err := fmt.Fprintln(out, "No recent alerts.")
		return err
	}

	table := newTable("WHEN", "SEVERITY", "MACHINE", "MESSAGE")
	for _, a := range resp.Alerts {
		when := "—"
		if a.CreatedAt != nil {
			when = formatElapsed(max(0, int64(time.Since(*a.CreatedAt).Seconds()))) + " ago"
		}
		host := a.MachineName
		if host == "" {
			host = a.Hostname
		}
		table.addRow(1, when, a.Severity, host, a.Message)
	}
	return table.write(out)
}
