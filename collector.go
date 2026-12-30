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

	r.CPU = measureCPU(ctx, cpuSampleInterval, cpuTimes)

	if r == (ResourceReading{}) || !r.valid() {
		return nil
	}
	return &r
}

func cpuTimes(ctx context.Context) (total, busy float64, ok bool) {
	times, err := cpu.TimesWithContext(ctx, false)
	if err != nil || len(times) != 1 {
		return 0, 0, false
	}
	t := times[0]
	// Guest time is already part of user and nice time.
	busy = t.User + t.System + t.Nice + t.Irq + t.Softirq + t.Steal
	return busy + t.Idle + t.Iowait, busy, true
}

// measureCPU returns the busy percentage between two samples. macOS can return
// the same cached counters twice, which says nothing about the load, so it
// keeps sampling until they advance and gives no reading if they never do.
func measureCPU(ctx context.Context, interval time.Duration, sample func(context.Context) (total, busy float64, ok bool)) *float64 {
	total, busy, ok := sample(ctx)
	if !ok {
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
		nextTotal, nextBusy, ok := sample(ctx)
		if !ok {
			return nil
		}
		if nextTotal > total {
			v := math.Min(100, math.Max(0, (nextBusy-busy)/(nextTotal-total)*100))
			return &v
		}
	}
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
