package main

import (
	"os"
	"strings"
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
	got := parseMountinfo("36 35 98:0 / /mnt/two\\040words rw shared:1 - ext4 /dev/a rw\n40 36 0:5 /sub /mnt/b\\134c rw - tmpfs none rw\n52 36 0:44 / /srv/data rw - zfs tank/data rw\n")
	if got["36"] != (mountEntry{mountPoint: "/mnt/two words", fsType: "ext4", source: "/dev/a"}) ||
		got["40"] != (mountEntry{mountPoint: `/mnt/b\c`, fsType: "tmpfs", source: "none"}) ||
		got["52"] != (mountEntry{mountPoint: "/srv/data", fsType: "zfs", source: "tank/data"}) ||
		len(got) != 3 {
		t.Fatalf("%+v", got)
	}
	if label := zfsSharedSpace(got["52"].fsType, got["52"].source); label != "ZFS tank" {
		t.Fatalf("zfs shared space = %q", label)
	}
}

func TestMeasureResourcesLinux(t *testing.T) {
	r := measureResources(5 * time.Second)
	if r == nil || !r.valid() {
		t.Fatalf("invalid resource reading: %+v", r)
	}
	if r.CPU == nil || *r.CPU < 0 || *r.CPU > 100 {
		t.Errorf("CPU: %v", r.CPU)
	}
	if r.RAMUsed == nil || r.RAMTotal == nil || *r.RAMTotal == 0 || *r.RAMUsed > *r.RAMTotal {
		t.Errorf("RAM: used=%v total=%v", r.RAMUsed, r.RAMTotal)
	}
	if r.Received == nil || r.Sent == nil {
		t.Errorf("network: recv=%v sent=%v", r.Received, r.Sent)
	}
	if r.Uptime == nil {
		t.Errorf("uptime is nil")
	}
	wantBoot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err == nil && r.Boot != strings.ToLower(strings.TrimSpace(string(wantBoot))) {
		t.Errorf("boot = %q, want %q", r.Boot, strings.TrimSpace(string(wantBoot)))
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
