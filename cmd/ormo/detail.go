package main

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

func machineLabel(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), "-"))
}

func resolveMachine(fleet []machine, selector string) (string, error) {
	selector = strings.TrimSpace(selector)
	label := machineLabel(selector)
	var matches []machine
	for _, m := range fleet {
		if m.ID == selector {
			return m.ID, nil
		}
		if machineLabel(m.Name) == label || strings.EqualFold(m.Hostname, selector) {
			matches = append(matches, m)
		}
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("no machine matches %q; run ormo status to see your fleet", selector)
	case 1:
		if matches[0].ID == "" {
			return "", errors.New("machine ID missing from server response")
		}
		return matches[0].ID, nil
	default:
		var choices []string
		for _, m := range matches {
			choices = append(choices, fmt.Sprintf("%s (%s)", terminalText(m.Name), terminalText(m.ID)))
		}
		return "", fmt.Errorf("%q matches multiple machines; use an ID: %s", selector, strings.Join(choices, ", "))
	}
}

type machineDetail struct {
	machine
	CPU *struct {
		Model string
		Cores int
	}
	Memory *struct{ UsedBytes, TotalBytes int64 }
	Disks  []struct {
		Mount                 string
		UsedBytes, TotalBytes int64
		UsedPct               *float64
	}
	TopProcesses []struct {
		Name     string
		PID      int
		CPUPct   *float64
		RSSBytes int64
	}
}

func (d *machineDetail) write(out io.Writer) error {
	identity := newTable("MACHINE", "VALUE")
	identity.add("Name", d.Name)
	identity.addRow(1, "Status", d.Status)
	identity.add("Last seen", d.lastSeen())
	identity.add("Hostname", d.Hostname)
	if d.Status != "pending" {
		identity.add("System", strings.TrimSpace(d.OS+" "+d.Arch))
	}
	if d.Group != nil {
		identity.add("Group", d.Group.Name)
	}
	if d.AgentVersion != "" {
		identity.add("Agent", d.AgentVersion)
	}
	if err := identity.write(out); err != nil {
		return err
	}
	if d.Status == "pending" {
		_, err := fmt.Fprintln(out, "\nWaiting for the first heartbeat.")
		return err
	}
	if d.Metrics == nil {
		_, err := fmt.Fprintln(out, "\nNo telemetry available.")
		return err
	}

	telemetry := newTable("METRIC", "LAST REPORTED VALUE")
	x := d.Metrics
	if x.UptimeSec != nil {
		telemetry.add("Uptime", formatElapsed(*x.UptimeSec))
	}
	cpu := formatPercent(x.CPUPct)
	if d.CPU != nil {
		cpu += fmt.Sprintf("  %s (%d cores)", d.CPU.Model, d.CPU.Cores)
	}
	telemetry.add("CPU", cpu)
	memory := formatPercent(x.MemPct)
	if d.Memory != nil {
		memory += "  " + byteSize(float64(d.Memory.UsedBytes)) + " / " + byteSize(float64(d.Memory.TotalBytes))
	}
	telemetry.add("Memory", memory)
	if len(d.Disks) == 0 {
		telemetry.add("Disk", formatPercent(x.DiskPct))
	}
	if x.TempC != nil {
		telemetry.add("Temperature", fmt.Sprintf("%.1f °C", *x.TempC))
	}
	if x.NetRxBps != nil && x.NetTxBps != nil {
		telemetry.add("Network", fmt.Sprintf("↓ %s/s  ↑ %s/s", byteSize(*x.NetRxBps), byteSize(*x.NetTxBps)))
	}
	if _, err := fmt.Fprintln(out); err != nil {
		return err
	}
	if err := telemetry.write(out); err != nil {
		return err
	}

	if len(d.Disks) > 0 {
		if _, err := fmt.Fprintln(out, "\nDisks"); err != nil {
			return err
		}
		disks := newTable("USE", "USED", "TOTAL", "MOUNT")
		for _, disk := range d.Disks {
			disks.add(formatPercent(disk.UsedPct), byteSize(float64(disk.UsedBytes)), byteSize(float64(disk.TotalBytes)), disk.Mount)
		}
		if err := disks.write(out, 0, 1, 2); err != nil {
			return err
		}
	}
	if len(d.TopProcesses) > 0 {
		if _, err := fmt.Fprintln(out, "\nTop processes"); err != nil {
			return err
		}
		processes := newTable("PID", "NAME", "CPU", "MEMORY (RSS)")
		for _, p := range d.TopProcesses[:min(5, len(d.TopProcesses))] {
			processes.add(strconv.Itoa(p.PID), p.Name, formatPercent(p.CPUPct), byteSize(float64(p.RSSBytes)))
		}
		return processes.write(out, 0, 2, 3)
	}
	return nil
}

func byteSize(n float64) string {
	if n < 1024 {
		return fmt.Sprintf("%.0f B", n)
	}
	units := [...]string{"KiB", "MiB", "GiB", "TiB", "PiB"}
	n /= 1024
	i := 0
	for n >= 1024 && i < len(units)-1 {
		n /= 1024
		i++
	}
	return fmt.Sprintf("%.1f %s", n, units[i])
}
