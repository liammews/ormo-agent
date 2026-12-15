package main

import (
	"reflect"
	"testing"
)

// Trimmed from an Unraid container started with -v /mnt:/disks/mnt:ro. /mnt itself is
// in RAM; the array, two pools (one with a space in its name, one ZFS with a
// dataset), the per-disk array mounts, an unassigned disk, a remote share and Docker's
// own overlay below the cache pool.
const unraidMountinfo = `1218 1100 0:345 / / rw,relatime - overlay overlay rw
1229 1218 0:20 /mnt /disks/mnt ro,relatime - rootfs rootfs rw
1230 1229 0:49 / /disks/mnt/user ro,relatime - fuse.shfs shfs rw
1231 1229 0:50 / /disks/mnt/user0 ro,relatime - fuse.shfs shfs rw
1232 1229 8:17 / /disks/mnt/disk1 ro,relatime - xfs /dev/md1p1 rw
1233 1229 8:33 / /disks/mnt/disk2 ro,relatime - xfs /dev/md2p1 rw
1234 1229 0:51 / /disks/mnt/cache ro,relatime - btrfs /dev/nvme0n1p1 rw
1235 1234 0:52 / /disks/mnt/cache/system/docker/overlay2/abc/merged ro - overlay overlay rw
1236 1229 0:53 / /disks/mnt/fast\040pool ro,relatime - btrfs /dev/nvme1n1p1 rw
1236 1229 0:53 / /disks/mnt/fast\040pool ro,relatime - btrfs /dev/nvme1n1p1 rw
1237 1229 0:60 / /disks/mnt/tank ro - zfs tank rw
1238 1237 0:61 / /disks/mnt/tank/media ro - zfs tank/media rw
1239 1229 0:21 / /disks/mnt/disks ro - tmpfs tmpfs rw
1240 1239 8:49 / /disks/mnt/disks/Backup ro - ext4 /dev/sdd1 rw
1241 1229 0:22 / /disks/mnt/remotes/nas_media ro - cifs //nas/media rw
1242 1229 0:62 / /disks/mnt/.ix-apps ro - zfs tank/ix-apps rw
1250 1218 0:53 / /disksother ro - xfs /dev/sdb1 rw
1251 1218 0:54 / /data rw - ext4 /dev/sda1 rw
`

func TestDiskCandidatesUnraid(t *testing.T) {
	var got []string
	for _, m := range diskCandidates("/disks/", mountsUnder(unraidMountinfo, "/disks"), true) {
		got = append(got, m.point)
	}
	// Datasets and overlays inside a pool stay in the list here; mountedDisks drops
	// whatever is inside a disk it has already reported.
	want := []string{
		"/disks/mnt/user",
		"/disks/mnt/cache",
		"/disks/mnt/disks/Backup",
		"/disks/mnt/fast pool",
		"/disks/mnt/tank",
		"/disks/mnt/tank/media",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("candidates =\n%q\nwant\n%q", got, want)
	}
	// Off Unraid, a /mnt/disk1 is just another disk.
	other := diskCandidates("/disks", mountsUnder(unraidMountinfo, "/disks"), false)
	if len(other) != len(want)+3 {
		t.Errorf("off Unraid: %q", other)
	}
	if mountsUnder(unraidMountinfo, "") != nil {
		t.Error("an empty folder matched")
	}
}

func TestInsideAny(t *testing.T) {
	reported := []string{"/disks/mnt/tank", "/disks/mnt/user/"}
	for point, want := range map[string]bool{
		"/disks/mnt/tank/media": true,
		"/disks/mnt/tank":       false,
		"/disks/mnt/tankx":      false,
		"/disks/mnt/user/a":     true,
	} {
		if got := insideAny(point, reported); got != want {
			t.Errorf("insideAny(%q) = %v", point, got)
		}
	}
}

func TestUnescapeMountinfo(t *testing.T) {
	for in, want := range map[string]string{
		`/a\040b`:   "/a b",
		`/tab\011x`: "/tab\tx",
		`/end\134`:  `/end\`,
		`/bad\9`:    `/bad\9`,
		`/plain`:    "/plain",
	} {
		if got := unescapeMountinfo(in); got != want {
			t.Errorf("unescape(%q) = %q, want %q", in, got, want)
		}
	}
}
