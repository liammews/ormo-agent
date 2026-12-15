//go:build linux

package main

import (
	"os"
	"strings"
)

// currentBootID is the kernel's random id for this boot. Containers see the host's,
// so the Home Assistant app and Docker installs notice the host restarting, not
// the container.
func currentBootID() string {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}
