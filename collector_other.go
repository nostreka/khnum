//go:build !linux && !darwin

package main

import (
	"context"
	"strconv"

	"github.com/shirou/gopsutil/v4/host"
)

func bootIdentifier(ctx context.Context) string {
	if bt, err := host.BootTimeWithContext(ctx); err == nil && bt > 0 {
		return strconv.FormatUint(bt, 10)
	}
	return ""
}
