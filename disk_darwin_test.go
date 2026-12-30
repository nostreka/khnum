//go:build darwin

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestMeasureMountDarwin(t *testing.T) {
	var st unix.Statfs_t
	if err := unix.Statfs("/", &st); err != nil {
		t.Fatal(err)
	}
	root := measureMount("/")
	if root.Outcome != mountOK || root.Usage == nil || root.Usage.TotalBytes != st.Blocks*uint64(st.Bsize) {
		t.Fatalf("/: %+v %+v", root, root.Usage)
	}
	if unix.ByteSliceToString(st.Fstypename[:]) == "apfs" && !strings.HasPrefix(root.Usage.SharedSpace, "APFS disk") {
		t.Errorf("expected APFS shared space label for /, got %q", root.Usage.SharedSpace)
	}
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.Symlink("/", link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{dir, filepath.Join(dir, "missing"), link} {
		if got := measureMount(path); got.Outcome != mountNotMounted || got.Usage != nil {
			t.Errorf("%s: %+v", path, got)
		}
	}
}

func TestMeasureResourcesDarwin(t *testing.T) {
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
	if r.Boot == "" {
		t.Errorf("boot identifier is empty")
	}
}
