package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

func currentCredentials() (credentials, error) {
	override := strings.TrimRight(os.Getenv("ORMO_API_URL"), "/")
	if key := os.Getenv("ORMO_API_KEY"); key != "" {
		return credentials{APIURL: override, Key: key}, nil
	}
	path, err := credentialsPath()
	if err != nil {
		return credentials{}, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return credentials{}, errors.New("run ormo login to list your machines")
	}
	if err != nil {
		return credentials{}, err
	}
	var c credentials
	if json.Unmarshal(data, &c) != nil || c.Key == "" || !safeURL(c.APIURL) {
		return credentials{}, errors.New("invalid saved credentials; run ormo login again")
	}
	if override != "" && override != strings.TrimRight(c.APIURL, "/") {
		return credentials{}, errors.New("your saved login is for another API URL; run ormo login for this server")
	}
	return c, nil
}

const statusUsage = "ormo status [machine] [--watch] [--json]"

type machine struct {
	ID, Name, Hostname, OS, Status, Arch, AgentVersion string
	LastSeenAt                                         *time.Time
	Metrics                                            *struct {
		UptimeSec                      *int64
		CPUPct, MemPct, DiskPct, TempC *float64
		NetRxBps, NetTxBps             *float64
	}
	Group  *struct{ Name string }
	Counts *struct {
		Services            int
		Containers          int
		ContainersUnhealthy int
	}
}

func (m machine) lastSeen() string {
	if m.LastSeenAt != nil {
		return formatElapsed(max(0, int64(time.Since(*m.LastSeenAt).Seconds()))) + " ago"
	}
	if m.Status == "pending" {
		return "never"
	}
	return "—"
}

func reorderArgs(args []string, valueFlags map[string]bool) []string {
	var flags, positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i:]...)
			break
		}
		if strings.HasPrefix(arg, "-") {
			flags = append(flags, arg)
			name := strings.TrimLeft(arg, "-")
			if !strings.Contains(name, "=") && valueFlags[name] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
		} else {
			positional = append(positional, arg)
		}
	}
	return append(flags, positional...)
}

func showStatus(ctx context.Context, args []string, out io.Writer) error {
	return showStatusWithErr(ctx, args, out, os.Stderr)
}

func showStatusWithErr(ctx context.Context, args []string, out, errOut io.Writer) error {
	flags := flag.NewFlagSet("ormo status", flag.ContinueOnError)
	watch := flags.Bool("watch", false, "refresh every five seconds")
	asJSON := flags.Bool("json", false, "output JSON (one object per line with --watch)")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "Usage: "+statusUsage+"\nShow fleet status or select one machine by name, hostname or ID.")
		flags.PrintDefaults()
	}
	// flag stops at the first positional argument. Accept flags in any position.
	if err := flags.Parse(reorderArgs(args, nil)); err != nil {
		return err
	}
	if flags.NArg() > 1 || (flags.NArg() == 1 && strings.TrimSpace(flags.Arg(0)) == "") {
		return errors.New("usage: " + statusUsage)
	}
	c, err := currentCredentials()
	if err != nil {
		return err
	}
	client, err := newAPI(c.APIURL)
	if err != nil {
		return err
	}
	selector := flags.Arg(0)
	var id string
	// Resolve the selector once; a rename during a watch must not switch machines.
	refresh := func() (statusSnapshot, error) {
		if id == "" {
			var fleet struct{ Machines []machine }
			raw, err := client.statusGET(ctx, "/api/v1/machines", c.Key, &fleet)
			if err != nil {
				return statusSnapshot{}, err
			}
			if fleet.Machines == nil {
				return statusSnapshot{}, errors.New("invalid machine list from server")
			}
			if selector == "" {
				return statusSnapshot{fleet: fleet.Machines, raw: raw}, nil
			}
			resolved, err := resolveMachine(fleet.Machines, selector)
			if err != nil {
				return statusSnapshot{}, err
			}
			id = resolved
		}
		var detail machineDetail
		raw, err := client.statusGET(ctx, "/api/v1/machines/"+url.PathEscape(id), c.Key, &detail)
		if err != nil {
			return statusSnapshot{}, err
		}
		if detail.ID != id {
			return statusSnapshot{}, errors.New("invalid machine detail from server")
		}
		return statusSnapshot{detail: &detail, raw: raw}, nil
	}
	if *watch {
		if *asJSON {
			return watchStatusJSON(ctx, out, errOut, 5*time.Second, refresh)
		}
		return watchStatus(ctx, out, 5*time.Second, refresh)
	}
	snapshot, err := refresh()
	if err != nil {
		return err
	}
	if *asJSON {
		return snapshot.writeJSON(out, false)
	}
	return snapshot.write(out)
}

type statusSnapshot struct {
	fleet  []machine
	detail *machineDetail
	raw    json.RawMessage
}

func writeFormattedJSON(out io.Writer, raw json.RawMessage, compact bool) error {
	var buf bytes.Buffer
	if compact {
		if err := json.Compact(&buf, raw); err != nil {
			return err
		}
	} else {
		if err := json.Indent(&buf, raw, "", "  "); err != nil {
			return err
		}
	}
	buf.WriteByte('\n')
	_, err := out.Write(buf.Bytes())
	return err
}

func (s statusSnapshot) writeJSON(out io.Writer, compact bool) error {
	return writeFormattedJSON(out, s.raw, compact)
}

func (s statusSnapshot) write(out io.Writer) error {
	if s.detail != nil {
		return s.detail.write(out)
	}
	if len(s.fleet) == 0 {
		_, err := fmt.Fprintln(out, "No machines in this workspace.")
		return err
	}
	table := newTable("NAME", "STATUS", "UPTIME", "CPU", "RAM", "LAST SEEN", "HOSTNAME", "OS", "GROUP")
	for _, m := range s.fleet {
		group := "—"
		if m.Group != nil {
			group = m.Group.Name
		}
		uptime, cpu, ram := "—", "—", "—"
		if m.Status == "online" && m.Metrics != nil {
			if m.Metrics.UptimeSec != nil {
				uptime = formatElapsed(*m.Metrics.UptimeSec)
			}
			cpu, ram = formatPercent(m.Metrics.CPUPct), formatPercent(m.Metrics.MemPct)
		}
		table.addRow(1, m.Name, m.Status, uptime, cpu, ram, m.lastSeen(), m.Hostname, m.OS, group)
	}
	return table.write(out, 2, 3, 4)
}

func formatPercent(value *float64) string {
	if value == nil {
		return "—"
	}
	return fmt.Sprintf("%.0f%%", *value)
}

func formatElapsed(seconds int64) string {
	switch {
	case seconds >= 86400:
		return fmt.Sprintf("%dd %dh", seconds/86400, seconds%86400/3600)
	case seconds >= 3600:
		return fmt.Sprintf("%dh %dm", seconds/3600, seconds%3600/60)
	case seconds >= 60:
		return fmt.Sprintf("%dm", seconds/60)
	default:
		return fmt.Sprintf("%ds", seconds)
	}
}

func (a api) statusGET(ctx context.Context, path, key string, data any) (json.RawMessage, error) {
	resp, err := a.get(ctx, path, key)
	if err != nil {
		return nil, retryableRefresh{err}
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return nil, errors.New("invalid or revoked workspace API key; run ormo login again or update ORMO_API_KEY")
	case http.StatusNotFound:
		return nil, errors.New("machine or endpoint no longer available; refresh with ormo status")
	case http.StatusOK:
		body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if err != nil {
			return nil, retryableRefresh{err}
		}
		if err := json.Unmarshal(body, data); err != nil {
			return nil, retryableRefresh{err}
		}
		return json.RawMessage(body), nil
	default:
		err := fmt.Errorf("couldn't fetch status (HTTP %d)", resp.StatusCode)
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout {
			return nil, retryableRefresh{err}
		}
		return nil, err
	}
}
