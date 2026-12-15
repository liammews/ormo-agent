//go:build !linux

package main

// Disks mounted into a container are a Linux-only setup.
func mountedDisks(string, []mountEntry, uint64, bool) []DiskSample { return nil }

func deviceOf(string) (uint64, bool) { return 0, false }
