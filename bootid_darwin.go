//go:build darwin

package main

import (
	"strings"

	"golang.org/x/sys/unix"
)

// currentBootID is macOS's id for this boot. Unlike the boot time, it doesn't move
// when the clock is corrected.
func currentBootID() string {
	id, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(id)
}
