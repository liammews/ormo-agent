package main

import "golang.org/x/sys/unix"

// clockSynced asks the kernel whether NTP has the clock in sync (adjtimex, read only).
func clockSynced() *bool {
	var tx unix.Timex
	state, err := unix.Adjtimex(&tx)
	if err != nil {
		return nil
	}
	ok := state != unix.TIME_ERROR && tx.Status&unix.STA_UNSYNC == 0
	return &ok
}
