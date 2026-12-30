package main

import (
	"syscall"
	"testing"
	"time"
)

// Catches: the numbers of the parent filesystem reported for a disk that is gone.
func TestMeasureMountNeedsAMount(t *testing.T) {
	var st syscall.Statfs_t
	if err := syscall.Statfs("/", &st); err != nil {
		t.Fatal(err)
	}
	root := measureMount("/")
	if root.Outcome != mountOK || root.Usage.TotalBytes != st.Blocks*uint64(st.Frsize) || root.Usage.InodesTotal != st.Files {
		t.Errorf("/: %+v %+v", root, root.Usage)
	}
	dir := t.TempDir()
	for _, path := range []string{dir, dir + "/missing"} {
		if got := measureMount(path); got.Outcome != mountNotMounted || got.Usage != nil {
			t.Errorf("%s: %+v", path, got)
		}
	}
	if got := measureMount("/proc"); got.Outcome != mountUnmeasured || got.Usage != nil {
		t.Errorf("a mount without capacity: %+v", got)
	}
}

func TestParseMountinfo(t *testing.T) {
	got := parseMountinfo("36 35 98:0 / /mnt/two\\040words rw shared:1 - ext4 /dev/a rw\n40 36 0:5 /sub /mnt/b\\134c rw - tmpfs none rw\n")
	if got["36"] != "/mnt/two words" || got["40"] != `/mnt/b\c` || len(got) != 2 {
		t.Fatalf("%q", got)
	}
}

func TestHangingMountDoesNotBlockOthers(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	got := measureMounts([]string{"/lost", "/"}, func(mount string) MountReading {
		if mount == "/lost" {
			<-release
		}
		return MountReading{Mount: mount, Outcome: mountOK, Usage: &FilesystemUsage{TotalBytes: 1}}
	}, 100*time.Millisecond)
	if got[0].Outcome != mountUnmeasured || got[0].Usage != nil || got[1].Outcome != mountOK {
		t.Fatalf("%+v", got)
	}
}
