//go:build !linux

package main

import (
	"context"
	"time"
)

// UnitWatcher: systemd is Linux only.
type UnitWatcher struct{}

func NewUnitWatcher() *UnitWatcher                               { return &UnitWatcher{} }
func (*UnitWatcher) Failed(context.Context, time.Time) *[]string { return nil }
