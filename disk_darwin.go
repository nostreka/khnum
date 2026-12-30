//go:build darwin

package main

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

const canMeasureMounts = true

// measureMount reads the filesystem mounted exactly at mount on macOS.
// When a volume is unmounted, statfs on an empty directory reports the parent
// mount's Mntonname, so only an exact Mntonname match counts as mounted.
func measureMount(mount string) MountReading {
	reading := MountReading{Mount: mount, Outcome: mountUnmeasured}
	fi, err := os.Lstat(mount)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			reading.Outcome = mountNotMounted
		}
		return reading
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		reading.Outcome = mountNotMounted
		return reading
	}
	var st unix.Statfs_t
	if err := unix.Statfs(mount, &st); err != nil {
		if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENOTDIR) {
			reading.Outcome = mountNotMounted
		}
		return reading
	}
	if unix.ByteSliceToString(st.Mntonname[:]) != mount {
		reading.Outcome = mountNotMounted
		return reading
	}
	unit := uint64(st.Bsize)
	usage := &FilesystemUsage{
		SharedSpace:    apfsSharedSpace(unix.ByteSliceToString(st.Fstypename[:]), unix.ByteSliceToString(st.Mntfromname[:])),
		TotalBytes:     st.Blocks * unit,
		FreeBytes:      st.Bfree * unit,
		AvailableBytes: st.Bavail * unit,
		InodesTotal:    st.Files,
		InodesFree:     st.Ffree,
	}
	if usage.InodesFree > usage.InodesTotal {
		usage.InodesTotal, usage.InodesFree = 0, 0
	}
	if usage.valid() {
		reading.Outcome, reading.Usage = mountOK, usage
	}
	return reading
}
