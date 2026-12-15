package main

import "testing"

func TestSkipDarwinMount(t *testing.T) {
	cases := []struct {
		mount, fstype string
		opts          []string
		skip          bool
	}{
		// Seen on a real Mac mini.
		{"/Users/me/Library/Developer/CoreDevice/DeviceFS", "devicefs", nil, true},
		{"/private/var/run/com.apple.security.cryptexd/mnt/com.apple.iPhoneOS.SimulatorRuntime-v24.2.1.HdtZuI", "apfs", []string{"ro", "local"}, true},
		{"/Volumes/Google Chrome", "hfs", []string{"ro", "nosuid", "local", "quarantine"}, true},
		{"/Volumes/OpenBot 0.81.1", "hfs", []string{"ro", "local"}, true},
		{"/Library/Developer/CoreSimulator/Volumes/iOS_22C150", "apfs", []string{"local"}, true},
		{"/Volumes/Recovery", "apfs", []string{"local", "nobrowse"}, true},
		// Real disks.
		{"/Volumes/Backup", "apfs", []string{"local", "journaled"}, false},
		{"/Volumes/Photos", "exfat", []string{"local"}, false},
		{"/Volumes/Old PC", "ntfs", []string{"ro", "local"}, false},
		{"/Volumes/Archive", "hfs", []string{"local", "journaled"}, false},
	}
	for _, c := range cases {
		if got := skipDarwinMount(c.mount, c.fstype, c.opts); got != c.skip {
			t.Errorf("skipDarwinMount(%q, %q, %v) = %v, want %v", c.mount, c.fstype, c.opts, got, c.skip)
		}
	}
}
