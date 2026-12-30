package main

import (
	"context"
	"math"
	"net"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/mem"
	gnet "github.com/shirou/gopsutil/v4/net"
)

const cpuSampleInterval = 500 * time.Millisecond

// measureResources collects host resource readings independently so a failure
// in one subsystem leaves only that measurement nil.
func measureResources(timeout time.Duration) *ResourceReading {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	var r ResourceReading

	if vm, err := mem.VirtualMemoryWithContext(ctx); err == nil && vm != nil && vm.Total > 0 && vm.Used <= vm.Total {
		used, total := vm.Used, vm.Total
		r.RAMUsed = &used
		r.RAMTotal = &total
	}

	if recv, sent, ok := measureNetworkBytes(ctx); ok {
		r.Received = &recv
		r.Sent = &sent
	}

	if u, err := host.UptimeWithContext(ctx); err == nil {
		r.Uptime = &u
	}

	r.Boot = bootIdentifier(ctx)

	if pcts, err := cpu.PercentWithContext(ctx, cpuSampleInterval, false); err == nil && len(pcts) == 1 {
		v := pcts[0]
		if !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= 100 {
			r.CPU = &v
		}
	}

	if r == (ResourceReading{}) || !r.valid() {
		return nil
	}
	return &r
}

func measureNetworkBytes(ctx context.Context) (recv, sent uint64, ok bool) {
	counters, err := gnet.IOCountersWithContext(ctx, true)
	if err != nil || len(counters) == 0 {
		return 0, 0, false
	}
	var loopback map[string]bool
	if ifaces, err := net.Interfaces(); err == nil {
		loopback = make(map[string]bool, len(ifaces))
		for _, iface := range ifaces {
			if iface.Flags&net.FlagLoopback != 0 {
				loopback[iface.Name] = true
			}
		}
	}
	return sumNonLoopbackBytes(counters, loopback)
}

func sumNonLoopbackBytes(counters []gnet.IOCountersStat, loopback map[string]bool) (recv, sent uint64, ok bool) {
	if len(counters) == 0 {
		return 0, 0, false
	}
	for _, c := range counters {
		if loopback != nil {
			if loopback[c.Name] {
				continue
			}
		} else if c.Name == "lo" || c.Name == "lo0" {
			continue
		}
		ok = true
		recv += c.BytesRecv
		sent += c.BytesSent
	}
	return recv, sent, ok
}
