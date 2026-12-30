package main

import (
	"context"
	"testing"
	"time"
)

func TestMeasureCPUWaitsForCounters(t *testing.T) {
	sampler := func(samples ...[2]float64) func(context.Context) (float64, float64, bool) {
		i := -1
		return func(context.Context) (float64, float64, bool) {
			i = min(i+1, len(samples)-1)
			return samples[i][0], samples[i][1], true
		}
	}
	measure := func(sample func(context.Context) (float64, float64, bool)) *float64 {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		return measureCPU(ctx, time.Millisecond, sample)
	}
	if v := measure(sampler([2]float64{100, 40}, [2]float64{100, 40}, [2]float64{200, 65})); v == nil || *v != 25 {
		t.Errorf("repeated counters: %v", v)
	}
	if v := measure(sampler([2]float64{100, 40}, [2]float64{200, 40})); v == nil || *v != 0 {
		t.Errorf("idle: %v", v)
	}
	if v := measure(sampler([2]float64{100, 40})); v != nil {
		t.Errorf("stuck counters gave a reading: %v", *v)
	}
}
