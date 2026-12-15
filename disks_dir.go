package main

// Disks from folders mounted into the container, for installs that are a single
// container (an Unraid template, a TrueNAS app). Mount host paths below ORMO_DISKS_DIR
// at the same path, and every disk found there is reported by its host path:
//
//	-v /mnt:/disks/mnt:ro              Unraid: the array (/mnt/user) and every pool
//	-v /mnt/tank:/disks/mnt/tank:ro    one disk, reported as /mnt/tank
//
// Docker binds a host path recursively, so the agent sees every mount below it. It
// reports a mount unless it's in RAM (the folder Docker creates when a pool isn't
// mounted), a network share, on the root disk, a repeat of a disk already reported, or
// inside one (a ZFS dataset inside its pool). On Unraid it also skips the per-disk
// mounts of the array (/mnt/disk1…) and /mnt/user0, which /mnt/user already covers.
//
// Only the mount points are used (statfs), never their contents, but unlike the
// sidecar in the compose file this gives the agent read-only access to those folders.

import (
	"bufio"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type mountEntry struct {
	point  string // inside the container
	fstype string
}

// Filesystems that are never a disk to report: network shares, and kernel or container
// plumbing. tmpfs and ramfs are where Docker creates a missing host folder.
var notDiskFSTypes = map[string]bool{
	"nfs": true, "nfs4": true, "cifs": true, "smb3": true, "smbfs": true, "9p": true,
	"fuse.sshfs": true, "fuse.rclone": true, "fuse.s3fs": true, "davfs": true,
	"tmpfs": true, "ramfs": true, "rootfs": true, "devtmpfs": true, "overlay": true,
	"proc": true, "sysfs": true, "cgroup": true, "cgroup2": true, "nsfs": true,
	"autofs": true, "squashfs": true, "fuse.lxcfs": true, "devpts": true, "mqueue": true,
}

// The array's per-disk mounts and its no-cache view, which /mnt/user covers.
var unraidArrayPart = regexp.MustCompile(`^/mnt/(disk[0-9]+|user0|rootshare)(/|$)`)

// mountsUnder returns the mounts below dir in a /proc/self/mountinfo body, in order,
// once each.
func mountsUnder(mountinfo, dir string) []mountEntry {
	dir = strings.TrimRight(dir, "/")
	if dir == "" {
		return nil
	}
	prefix := dir + "/"
	seen := map[string]bool{}
	var out []mountEntry
	scanner := bufio.NewScanner(strings.NewReader(mountinfo))
	for scanner.Scan() {
		// 36 35 98:0 /mnt1 /mnt/parent rw,noatime master:1 - ext3 /dev/root rw
		line := scanner.Text()
		fields := strings.Fields(line)
		_, after, ok := strings.Cut(line, " - ")
		if len(fields) < 5 || !ok {
			continue
		}
		point := unescapeMountinfo(fields[4])
		if !strings.HasPrefix(point, prefix) || seen[point] {
			continue
		}
		seen[point] = true
		fstype := ""
		if f := strings.Fields(after); len(f) > 0 {
			fstype = f[0]
		}
		out = append(out, mountEntry{point: point, fstype: fstype})
	}
	return out
}

// diskCandidates returns the mounts worth a statfs, Unraid's array first (it gets the
// read / write rates), then by path, so a pool comes before the datasets inside it.
func diskCandidates(dir string, mounts []mountEntry, unraid bool) []mountEntry {
	var out []mountEntry
	for _, m := range mounts {
		label := diskLabel(dir, m.point)
		if notDiskFSTypes[m.fstype] || strings.Contains(label, "/.") {
			continue
		}
		if unraid && unraidArrayPart.MatchString(label) {
			continue
		}
		out = append(out, m)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := diskLabel(dir, out[i].point), diskLabel(dir, out[j].point)
		if (a == "/mnt/user") != (b == "/mnt/user") {
			return a == "/mnt/user"
		}
		return a < b
	})
	return out
}

// insideAny reports whether point is below one of the given mount points.
func insideAny(point string, parents []string) bool {
	for _, p := range parents {
		if strings.HasPrefix(point, strings.TrimRight(p, "/")+"/") {
			return true
		}
	}
	return false
}

// unescapeMountinfo undoes the kernel's octal escapes (\040 for a space, and so on).
func unescapeMountinfo(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// diskLabel is the host path a mount under dir stands for.
func diskLabel(dir, point string) string {
	return "/" + strings.TrimLeft(strings.TrimPrefix(point, strings.TrimRight(dir, "/")), "/")
}

func readMountinfo() string {
	raw, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return ""
	}
	return string(raw)
}

// diskFromStatfs does the same sums as df and gopsutil: used excludes reserved blocks
// from both sides.
func diskFromStatfs(label string, bsize, blocks, free, avail uint64) (DiskSample, bool) {
	if blocks == 0 || free > blocks {
		return DiskSample{}, false
	}
	used := (blocks - free) * bsize
	pct := 0.0
	if denom := used + avail*bsize; denom > 0 {
		pct = float64(used) / float64(denom) * 100
	}
	return DiskSample{
		Mount:      label,
		TotalBytes: blocks * bsize,
		UsedBytes:  used,
		UsedPct:    clampPct(pct),
	}, true
}
