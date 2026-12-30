package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gnet "github.com/shirou/gopsutil/v4/net"
)

func TestSharedSpaceLabels(t *testing.T) {
	for _, tc := range []struct {
		name   string
		got    string
		expect string
	}{
		{"zfs root pool", zfsSharedSpace("zfs", "tank"), "ZFS tank"},
		{"zfs child dataset", zfsSharedSpace("zfs", "tank/var/lib/data"), "ZFS tank"},
		{"zfs empty source", zfsSharedSpace("zfs", ""), ""},
		{"zfs leading slash", zfsSharedSpace("zfs", "/bad"), ""},
		{"non-zfs ext4", zfsSharedSpace("ext4", "/dev/sda1"), ""},
		{"apfs volume", apfsSharedSpace("apfs", "/dev/disk3s5"), "APFS disk3"},
		{"apfs sealed snapshot", apfsSharedSpace("apfs", "/dev/disk3s1s1"), "APFS disk3"},
		{"apfs named snapshot", apfsSharedSpace("apfs", "com.apple.os.update-123@/dev/disk3s1"), "APFS disk3"},
		{"apfs multi-digit container", apfsSharedSpace("apfs", "/dev/disk12s2"), "APFS disk12"},
		{"apfs malformed", apfsSharedSpace("apfs", "/dev/disk"), ""},
		{"non-apfs hfs", apfsSharedSpace("hfs", "/dev/disk3s1"), ""},
		{"non-apfs smb", apfsSharedSpace("smbfs", "//user@host/share"), ""},
	} {
		if tc.got != tc.expect {
			t.Errorf("%s: got %q, want %q", tc.name, tc.got, tc.expect)
		}
	}
}

func TestSumNonLoopbackBytes(t *testing.T) {
	counters := []gnet.IOCountersStat{
		{Name: "lo", BytesRecv: 1000, BytesSent: 1000},
		{Name: "lo0", BytesRecv: 2000, BytesSent: 2000},
		{Name: "eth0", BytesRecv: 300, BytesSent: 400},
		{Name: "en0", BytesRecv: 50, BytesSent: 60},
	}

	recv, sent, ok := sumNonLoopbackBytes(counters, map[string]bool{"lo": true, "lo0": true})
	if !ok || recv != 350 || sent != 460 {
		t.Fatalf("with loopback map: got recv=%d sent=%d ok=%v", recv, sent, ok)
	}

	recv, sent, ok = sumNonLoopbackBytes(counters, nil)
	if !ok || recv != 350 || sent != 460 {
		t.Fatalf("fallback loopback filter: got recv=%d sent=%d ok=%v", recv, sent, ok)
	}

	if _, _, ok := sumNonLoopbackBytes(nil, map[string]bool{}); ok {
		t.Fatalf("expected ok=false for empty counters")
	}
}

func TestRunDiskResourcesOptIn(t *testing.T) {
	if !canMeasureMounts {
		t.Skip("mount measurement not supported on this OS")
	}
	cfgPath := filepath.Join(t.TempDir(), "disk.json")
	if err := os.WriteFile(cfgPath, []byte(`{"host":"h","installation":"i","mounts":["/"]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if code := runDisk([]string{"-json", cfgPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("without -resources: code=%d stderr=%s", code, stderr.String())
	}
	var plain FilesystemReport
	if err := json.Unmarshal(stdout.Bytes(), &plain); err != nil {
		t.Fatalf("decode plain report: %v", err)
	}
	if plain.Resources != nil {
		t.Fatalf("expected nil Resources without -resources, got %+v", plain.Resources)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runDisk([]string{"-json", "-resources", cfgPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("with -resources json: code=%d stderr=%s", code, stderr.String())
	}
	var withRes FilesystemReport
	if err := json.Unmarshal(stdout.Bytes(), &withRes); err != nil {
		t.Fatalf("decode resource report: %v", err)
	}
	if withRes.Resources == nil || !withRes.Resources.valid() {
		t.Fatalf("expected valid Resources with -resources, got %+v", withRes.Resources)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runDisk([]string{"-resources", cfgPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("with -resources text: code=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), `resources host="h" installation="i"`) {
		t.Fatalf("expected resources line in text output, got:\n%s", stdout.String())
	}
}
