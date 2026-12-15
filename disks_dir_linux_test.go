//go:build linux

package main

import (
	"os"
	"syscall"
	"testing"
)

func TestMountedDisksStatfs(t *testing.T) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs("/", &fs); err != nil || fs.Blocks == 0 {
		t.Skip("no statfs for /")
	}
	if typ := uint64(uint32(fs.Type)); typ == tmpfsMagic || typ == ramfsMagic {
		t.Skip("root is in RAM here")
	}
	// The same filesystem twice is reported once, by its label under the folder, and
	// nothing inside a reported disk is looked at.
	got := mountedDisks("/", []mountEntry{{"/", "ext4"}, {"/", "ext4"}, {"/dev/shm", "tmpfs"}}, 0, false)
	if len(got) != 1 || got[0].Mount != "/" || got[0].TotalBytes == 0 || got[0].FSType != "ext4" {
		t.Fatalf("got %+v", got)
	}
	// A path on the root disk is skipped once the root disk is known.
	dev, ok := deviceOf("/")
	if !ok {
		t.Fatal("no device for /")
	}
	if got := mountedDisks("/", []mountEntry{{"/", "ext4"}}, dev, true); len(got) != 0 {
		t.Errorf("root-disk folder reported: %+v", got)
	}
	// /dev/shm is tmpfs: a folder in RAM, as when a pool didn't mount.
	if _, err := os.Stat("/dev/shm"); err == nil {
		if got := mountedDisks("/", []mountEntry{{"/dev/shm", "tmpfs"}}, 0, false); len(got) != 0 {
			t.Errorf("tmpfs reported: %+v", got)
		}
	}
}
