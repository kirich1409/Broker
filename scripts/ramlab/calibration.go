package main

import (
	"slices"
	"time"

	"resourcebroker/internal/host"
)

type baseline struct {
	FreeDelta []int64 `json:"relative_free"`
	Elapsed   []int64 `json:"t"`
	P95       int64   `json:"p95_drop"`
	Max       int64   `json:"max_drop"`
	Reserve   int64   `json:"reserve"`
}

func allowance(series []int64) (p95, peak, reserve int64) {
	var drops []int64
	for i := 8; i < len(series); i++ {
		drops = append(drops, max(0, series[i-8]-series[i]))
	}
	slices.Sort(drops)
	peak = drops[len(drops)-1]
	const step = 16 * mib
	return drops[(95*len(drops)-1)/100], peak, max(1, (peak+step-1)/step) * step
}

func calibrate(seconds int) baseline {
	start := time.Now()
	var b baseline
	var initial int64
	for i := 0; i <= seconds*4; i++ {
		time.Sleep(time.Until(start.Add(time.Duration(i) * 250 * time.Millisecond)))
		free := host.FreeBytes()
		at := time.Since(start).Milliseconds()
		check(free != nil && at-int64(250*i) < 100, "invalid calibration")
		if i == 0 {
			initial = *free
		}
		b.Elapsed = append(b.Elapsed, at)
		b.FreeDelta = append(b.FreeDelta, *free-initial)
	}
	b.P95, b.Max, b.Reserve = allowance(b.FreeDelta)
	return b
}

func median(peaks []int64) int64 {
	check(len(peaks) >= 3, "fewer than three valid training observations")
	slices.Sort(peaks)
	i := len(peaks) / 2
	if len(peaks)%2 == 1 {
		return peaks[i]
	}
	return peaks[i-1] + (peaks[i]-peaks[i-1])/2
}
