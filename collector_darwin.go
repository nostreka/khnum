//go:build darwin

package main

import (
	"context"
	"strconv"
	"strings"

	"github.com/shirou/gopsutil/v4/host"
	"golang.org/x/sys/unix"
)

func bootIdentifier(ctx context.Context) string {
	if raw, err := unix.Sysctl("kern.bootsessionuuid"); err == nil {
		if id := strings.ToLower(strings.TrimSpace(raw)); id != "" && len(id) <= 256 {
			return id
		}
	}
	if bt, err := host.BootTimeWithContext(ctx); err == nil && bt > 0 {
		return strconv.FormatUint(bt, 10)
	}
	return ""
}
