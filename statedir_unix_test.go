//go:build linux || darwin

package main

import (
	"os"
	"syscall"
	"testing"
)

// A folder another user owns, like the appdata folder Unraid creates for a container
// (nobody:users, 0777), can't be made private, but the agent can still keep its files
// there.
func TestPrepareStateDirNotOwned(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can change any folder's mode")
	}
	// /tmp is the one folder every Unix box has that's writable but someone else's.
	info, err := os.Stat("/tmp")
	if err != nil || info.Mode().Perm()&0o002 == 0 {
		t.Skip("no world-writable /tmp")
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) == os.Geteuid() {
		t.Skip("/tmp is ours here")
	}
	if err := prepareStateDir("/tmp"); err != nil {
		t.Fatalf("prepareStateDir(/tmp) = %v", err)
	}
	if after, _ := os.Stat("/tmp"); after.Mode() != info.Mode() {
		t.Fatalf("/tmp's mode changed from %v to %v", info.Mode(), after.Mode())
	}
}
