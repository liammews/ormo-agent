//go:build linux

package main

import "syscall"

// Filesystems a host path lands on when the disk behind it isn't mounted: Docker
// creates the missing folder on the host's root, which on Unraid lives in RAM.
const (
	tmpfsMagic = 0x01021994
	ramfsMagic = 0x858458f6
)

// mountedDisks reports each candidate by its host path, skipping folders in RAM,
// folders on the root disk (rootDev, when known), repeats of a filesystem already
// reported, and mounts inside a disk already reported.
// Each disk carries its filesystem type, like a native agent's, which also tells Ormo
// it found its disks itself (a compose install's sidecar disks have none).
func mountedDisks(dir string, mounts []mountEntry, rootDev uint64, haveRoot bool) []DiskSample {
	seen := map[uint64]bool{}
	var reported []string
	var out []DiskSample
	for _, m := range mounts {
		point := m.point
		if insideAny(point, reported) {
			continue
		}
		var fs syscall.Statfs_t
		if err := syscall.Statfs(point, &fs); err != nil {
			continue
		}
		switch uint64(uint32(fs.Type)) {
		case tmpfsMagic, ramfsMagic:
			continue
		}
		dev, ok := deviceOf(point)
		if ok {
			if (haveRoot && dev == rootDev) || seen[dev] {
				continue
			}
			seen[dev] = true
		}
		bsize := uint64(fs.Bsize)
		if fs.Frsize > 0 {
			bsize = uint64(fs.Frsize)
		}
		if d, ok := diskFromStatfs(diskLabel(dir, point), bsize, fs.Blocks, fs.Bfree, fs.Bavail); ok {
			d.FSType = m.fstype
			out = append(out, d)
			reported = append(reported, point)
		}
	}
	return out
}

func deviceOf(path string) (uint64, bool) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return 0, false
	}
	return uint64(st.Dev), true
}
