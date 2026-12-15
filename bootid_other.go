//go:build !linux && !darwin

package main

// currentBootID: Windows has no boot id the agent can read simply. Uptime decides
// there: Windows counts it from a timer that the clock doesn't move.
func currentBootID() string { return "" }
