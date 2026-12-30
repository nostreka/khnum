package main

import (
	"fmt"
	"os"
	"strings"
	"syscall"
)

const (
	canMeasureMounts = true
	openPath         = 0x200000 // O_PATH, which package syscall does not name
)

// measureMount reads the filesystem mounted exactly at mount. When a disk is
// gone, its empty directory answers statfs with the numbers of the filesystem
// below, so the open directory must belong to a mount with this very path.
func measureMount(mount string) MountReading {
	reading := MountReading{Mount: mount, Outcome: mountUnmeasured}
	fd, openErr := syscall.Open(mount, openPath|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
	if openErr == nil {
		defer syscall.Close(fd)
	}
	table, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return reading
	}
	mounts := parseMountinfo(string(table))
	if openErr != nil {
		reading.Outcome = mountNotMounted
		for _, path := range mounts {
			if path == mount {
				reading.Outcome = mountUnmeasured
			}
		}
		return reading
	}
	info, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", fd))
	if err != nil {
		return reading
	}
	id := ""
	for line := range strings.Lines(string(info)) {
		if value, ok := strings.CutPrefix(line, "mnt_id:"); ok {
			id = strings.TrimSpace(value)
		}
	}
	if id == "" {
		return reading
	}
	if mounts[id] != mount {
		reading.Outcome = mountNotMounted
		return reading
	}
	var st syscall.Statfs_t
	if syscall.Fstatfs(fd, &st) != nil {
		return reading
	}
	unit := uint64(st.Frsize)
	if unit == 0 {
		unit = uint64(st.Bsize)
	}
	usage := &FilesystemUsage{TotalBytes: st.Blocks * unit, FreeBytes: st.Bfree * unit, AvailableBytes: st.Bavail * unit,
		InodesTotal: st.Files, InodesFree: st.Ffree}
	if usage.InodesFree > usage.InodesTotal {
		usage.InodesTotal, usage.InodesFree = 0, 0 // nonsense from some network filesystems
	}
	if usage.valid() {
		reading.Outcome, reading.Usage = mountOK, usage
	}
	return reading
}

// parseMountinfo maps mount IDs to mount points.
func parseMountinfo(table string) map[string]string {
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	mounts := make(map[string]string)
	for line := range strings.Lines(table) {
		if fields := strings.Fields(line); len(fields) > 4 {
			mounts[fields[0]] = unescape.Replace(fields[4])
		}
	}
	return mounts
}
