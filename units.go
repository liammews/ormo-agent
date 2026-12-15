package main

import (
	"sort"
	"strings"
)

// parseFailedUnits reads `systemctl list-units --state=failed --plain --no-legend`:
// one unit per line, its name first.
func parseFailedUnits(out string) []string {
	units := []string{}
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		name := strings.TrimPrefix(fields[0], "●")
		name = strings.TrimSpace(name)
		if name == "" && len(fields) > 1 {
			name = fields[1]
		}
		if name == "" || len(name) > 256 || seen[name] {
			continue
		}
		seen[name] = true
		units = append(units, name)
	}
	sort.Strings(units)
	if len(units) > 200 {
		units = units[:200]
	}
	return units
}
