package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"
	"sync"
)

const containersUsage = "ormo containers [machine] [--json]"

type containerItem struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Image         string   `json:"image"`
	State         string   `json:"state"`
	Status        string   `json:"status"`
	Health        string   `json:"health"`
	CPUPct        float64  `json:"cpuPct"`
	MemUsedBytes  int64    `json:"memUsedBytes"`
	MemLimitBytes int64    `json:"memLimitBytes"`
	NetRxBps      float64  `json:"netRxBps"`
	NetTxBps      float64  `json:"netTxBps"`
	Ports         []string `json:"ports"`
}

type containerEntry struct {
	MachineID   string `json:"machineId"`
	MachineName string `json:"machineName"`
	Online      bool   `json:"online"`
	containerItem
}

func showContainers(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("ormo containers", flag.ContinueOnError)
	asJSON := flags.Bool("json", false, "output JSON")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "Usage: "+containersUsage+"\nShow running Docker containers across the workspace or for one machine.")
		flags.PrintDefaults()
	}
	if err := flags.Parse(reorderArgs(args, nil)); err != nil {
		return err
	}
	if flags.NArg() > 1 || (flags.NArg() == 1 && strings.TrimSpace(flags.Arg(0)) == "") {
		return errors.New("usage: " + containersUsage)
	}

	c, err := currentCredentials()
	if err != nil {
		return err
	}
	client, err := newAPI(c.APIURL)
	if err != nil {
		return err
	}

	var fleet struct{ Machines []machine }
	if _, err := client.statusGET(ctx, "/api/v1/machines", c.Key, &fleet); err != nil {
		return err
	}
	if fleet.Machines == nil {
		return errors.New("invalid machine list from server")
	}

	selector := strings.TrimSpace(flags.Arg(0))
	var targets []machine
	if selector != "" {
		id, err := resolveMachine(fleet.Machines, selector)
		if err != nil {
			return err
		}
		for _, m := range fleet.Machines {
			if m.ID == id {
				targets = []machine{m}
				break
			}
		}
	} else {
		hasKnownCounts := false
		for _, m := range fleet.Machines {
			if m.Counts != nil && m.Counts.Containers > 0 {
				hasKnownCounts = true
				break
			}
		}
		for _, m := range fleet.Machines {
			if m.ID == "" || m.Status == "pending" {
				continue
			}
			if hasKnownCounts && (m.Counts == nil || m.Counts.Containers == 0) {
				continue
			}
			targets = append(targets, m)
		}
	}

	entries, err := fetchContainers(ctx, client, c.Key, targets)
	if err != nil {
		return err
	}

	if *asJSON {
		payload := struct {
			Containers []containerEntry `json:"containers"`
		}{Containers: entries}
		if payload.Containers == nil {
			payload.Containers = []containerEntry{}
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		return writeFormattedJSON(out, raw, false)
	}

	if len(entries) == 0 {
		if selector != "" {
			_, err := fmt.Fprintf(out, "No running containers on %s.\n", terminalText(selector))
			return err
		}
		_, err := fmt.Fprintln(out, "No running containers.")
		return err
	}

	singleHost := selector != ""
	var table *textTable
	if singleHost {
		table = newTable("CONTAINER", "HEALTH", "CPU", "MEMORY", "NETWORK", "UPTIME", "IMAGE")
	} else {
		table = newTable("CONTAINER", "HOST", "HEALTH", "CPU", "MEMORY", "NETWORK", "UPTIME", "IMAGE")
	}
	for _, e := range entries {
		health := e.Health
		if health == "" {
			health = "none"
		}
		cpu, mem, netRate, uptime := "—", "—", "—", "offline"
		if e.Online {
			cpu = fmt.Sprintf("%.1f%%", e.CPUPct)
			mem = byteSize(float64(e.MemUsedBytes))
			netRate = byteSize(e.NetRxBps+e.NetTxBps) + "/s"
			uptime = e.Status
			if uptime == "" {
				uptime = e.State
			}
		}
		if singleHost {
			table.addRow(1, e.Name, health, cpu, mem, netRate, uptime, e.Image)
		} else {
			table.addRow(2, e.Name, e.MachineName, health, cpu, mem, netRate, uptime, e.Image)
		}
	}
	if singleHost {
		return table.write(out, 2, 3, 4)
	}
	return table.write(out, 3, 4, 5)
}

func fetchContainers(ctx context.Context, client api, key string, targets []machine) ([]containerEntry, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	type result struct {
		entries []containerEntry
		err     error
	}
	results := make([]result, len(targets))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, m := range targets {
		wg.Add(1)
		go func(idx int, m machine) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			var detail struct {
				ID         string          `json:"id"`
				Name       string          `json:"name"`
				Hostname   string          `json:"hostname"`
				Status     string          `json:"status"`
				Containers []containerItem `json:"containers"`
			}
			if _, err := client.statusGET(ctx, "/api/v1/machines/"+url.PathEscape(m.ID), key, &detail); err != nil {
				results[idx] = result{err: err}
				return
			}
			hostName := detail.Name
			if hostName == "" {
				hostName = detail.Hostname
			}
			online := detail.Status == "online"
			out := make([]containerEntry, 0, len(detail.Containers))
			for _, item := range detail.Containers {
				if item.Ports == nil {
					item.Ports = []string{}
				}
				out = append(out, containerEntry{
					MachineID:     detail.ID,
					MachineName:   hostName,
					Online:        online,
					containerItem: item,
				})
			}
			results[idx] = result{entries: out}
		}(i, m)
	}
	wg.Wait()

	var all []containerEntry
	for _, r := range results {
		if r.err != nil {
			return nil, r.err
		}
		all = append(all, r.entries...)
	}
	sort.Slice(all, func(i, j int) bool {
		ni, nj := strings.ToLower(all[i].Name), strings.ToLower(all[j].Name)
		if ni != nj {
			return ni < nj
		}
		return strings.ToLower(all[i].MachineName) < strings.ToLower(all[j].MachineName)
	})
	return all, nil
}
