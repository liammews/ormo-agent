//go:build !linux

package main

import "time"

// OOMWatcher: only Linux reports out-of-memory kills.
type OOMWatcher struct{}

func NewOOMWatcher(string) *OOMWatcher            { return &OOMWatcher{} }
func (*OOMWatcher) Poll(time.Time) []MachineEvent { return nil }
func (*OOMWatcher) Close()                        {}
