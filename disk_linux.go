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
		for _, entry := range mounts {
			if entry.mountPoint == mount {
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
	entry, ok := mounts[id]
	if !ok || entry.mountPoint != mount {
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
	usage := &FilesystemUsage{
		SharedSpace:    zfsSharedSpace(entry.fsType, entry.source),
		TotalBytes:     st.Blocks * unit,
		FreeBytes:      st.Bfree * unit,
		AvailableBytes: st.Bavail * unit,
		InodesTotal:    st.Files,
		InodesFree:     st.Ffree,
	}
	if usage.InodesFree > usage.InodesTotal {
		usage.InodesTotal, usage.InodesFree = 0, 0 // nonsense from some network filesystems
	}
	if usage.valid() {
		reading.Outcome, reading.Usage = mountOK, usage
	}
	return reading
}

type mountEntry struct {
	mountPoint string
	fsType     string
	source     string
}

// parseMountinfo maps mount IDs to mount points, filesystem types and sources.
func parseMountinfo(table string) map[string]mountEntry {
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	mounts := make(map[string]mountEntry)
	for line := range strings.Lines(table) {
		fields := strings.Fields(line)
		if len(fields) <= 4 {
			continue
		}
		entry := mountEntry{mountPoint: unescape.Replace(fields[4])}
		for i := 6; i < len(fields); i++ {
			if fields[i] == "-" {
				if i+2 < len(fields) {
					entry.fsType = unescape.Replace(fields[i+1])
					entry.source = unescape.Replace(fields[i+2])
				}
				break
			}
		}
		mounts[fields[0]] = entry
	}
	return mounts
}
