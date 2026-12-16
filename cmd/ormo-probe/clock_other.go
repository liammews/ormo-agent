//go:build !linux

package main

// clockSynced is unknown off Linux; probes only run on Linux.
func clockSynced() *bool { return nil }
