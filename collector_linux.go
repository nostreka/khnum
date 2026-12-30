//go:build linux

package main

import (
	"context"
	"os"
	"strconv"
	"strings"

	"github.com/shirou/gopsutil/v4/host"
)

func bootIdentifier(ctx context.Context) string {
	if raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err == nil {
		if id := strings.ToLower(strings.TrimSpace(string(raw))); id != "" && len(id) <= 256 {
			return id
		}
	}
	if bt, err := host.BootTimeWithContext(ctx); err == nil && bt > 0 {
		return strconv.FormatUint(bt, 10)
	}
	return ""
}
