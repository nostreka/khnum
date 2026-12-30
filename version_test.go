package main

import (
	"runtime/debug"
	"testing"
)

func TestFormatVersion(t *testing.T) {
	noInfo := func() (*debug.BuildInfo, bool) { return nil, false }

	if got := formatVersion("dev", "", "", noInfo); got != "khnum dev" {
		t.Fatalf("got %q, want %q", got, "khnum dev")
	}

	if got := formatVersion("v0.1.0", "1234567890abcdef1234", "2026-12-30T08:00:00Z", noInfo); got != "khnum v0.1.0 (commit 1234567890ab, built 2026-12-30T08:00:00Z)" {
		t.Fatalf("got %q", got)
	}

	vcsInfo := func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{
			Main: debug.Module{Version: "(devel)"},
			Settings: []debug.BuildSetting{
				{Key: "vcs.revision", Value: "abcdef1234567890"},
				{Key: "vcs.modified", Value: "true"},
			},
		}, true
	}
	if got := formatVersion("dev", "", "", vcsInfo); got != "khnum dev (commit abcdef123456-dirty)" {
		t.Fatalf("got %q", got)
	}

	modInfo := func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{
			Main: debug.Module{Version: "v0.1.0"},
		}, true
	}
	if got := formatVersion("dev", "", "", modInfo); got != "khnum v0.1.0" {
		t.Fatalf("got %q", got)
	}
}
