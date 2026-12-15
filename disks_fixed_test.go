package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReadDiskStatsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats")
	// Real `stat -f` output from an Unraid box: the array and a btrfs cache pool.
	body := "/mnt/user 4096 1464608905 1187281779 1187281779\n/mnt/cache 4096 122096390 98431811 97000000\nbroken line\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got := readDiskStatsFile(path, time.Now())
	if len(got) != 2 {
		t.Fatalf("got %d disks: %+v", len(got), got)
	}
	array := got[0]
	if array.Mount != "/mnt/user" || array.TotalBytes != 1464608905*4096 || array.UsedBytes != (1464608905-1187281779)*4096 {
		t.Errorf("array = %+v", array)
	}
	if array.UsedPct < 18.9 || array.UsedPct > 19 {
		t.Errorf("array used %% = %v", array.UsedPct)
	}
	// A file the sidecar stopped updating is ignored.
	if stale := readDiskStatsFile(path, time.Now().Add(maxDiskStatsAge+time.Minute)); stale != nil {
		t.Errorf("stale file read: %+v", stale)
	}
}

func TestFixedDisksFromProbeFolders(t *testing.T) {
	probe := t.TempDir()
	t.Setenv("ORMO_DISKS", probe+"=/, /does/not/exist=/gone")
	t.Setenv("ORMO_DISK_STATS_PATH", "")
	got, ok := fixedDisks(context.Background(), 10, 20)
	if !ok || len(got) != 1 {
		t.Fatalf("ok=%v disks=%+v", ok, got)
	}
	if got[0].Mount != "/" || got[0].TotalBytes == 0 || got[0].ReadBps != 10 || got[0].WriteBps != 20 {
		t.Errorf("disk = %+v", got[0])
	}

	t.Setenv("ORMO_DISKS", "")
	if _, ok := fixedDisks(context.Background(), 0, 0); ok {
		t.Error("expected discovery when nothing is configured")
	}
}

func TestFixedDisksFromMountedFolders(t *testing.T) {
	// No mounts under this folder: nothing is configured, so discovery runs.
	t.Setenv("ORMO_DISKS", "")
	t.Setenv("ORMO_DISK_STATS_PATH", "")
	t.Setenv("ORMO_DISKS_DIR", "/ormo-test-nothing-mounted-here")
	if _, ok := fixedDisks(context.Background(), 0, 0); ok {
		t.Error("an empty disks folder should leave discovery on")
	}
}
