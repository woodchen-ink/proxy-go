package metrics

import (
	"runtime"
	"testing"
	"time"
)

func TestLatencyHistogramWindowAndClasses(t *testing.T) {
	var h latencyHistogram
	base := time.Unix(1_700_000_000, 0)

	h.record(base, true, 50*time.Microsecond)           // 第 0 档
	h.record(base, true, 3*time.Millisecond)            // <4ms 档
	h.record(base, false, 2*time.Minute)                // 溢出档
	h.record(base.Add(time.Minute), false, time.Second) // 正好落在 1s 上界, 归下一档

	snap := h.snapshot(base.Add(time.Minute))
	if len(snap.Hit) != len(snap.BoundsUs)+1 || len(snap.Origin) != len(snap.Hit) {
		t.Fatalf("档数不对: bounds=%d hit=%d origin=%d", len(snap.BoundsUs), len(snap.Hit), len(snap.Origin))
	}
	if snap.Hit[0] != 1 || snap.Hit[latencyBucketIndex(3*time.Millisecond)] != 1 {
		t.Fatalf("命中计数不对: %v", snap.Hit)
	}
	if snap.Origin[len(snap.Origin)-1] != 1 || snap.Origin[latencyBucketIndex(time.Second)] != 1 {
		t.Fatalf("回源计数不对: %v", snap.Origin)
	}
	if snap.BoundsUs[latencyBucketIndex(time.Second)] <= 1_000_000 {
		t.Fatalf("上界应为开区间: 1s 落在了上界 %d 的档", snap.BoundsUs[latencyBucketIndex(time.Second)])
	}

	// 窗口外的分钟不计入; 槽位被新分钟复用时清零
	later := base.Add(time.Duration(latencyHistSlots) * time.Minute)
	h.record(later, true, time.Millisecond)
	var total int64
	for _, n := range h.snapshot(later).Hit {
		total += n
	}
	if total != 1 {
		t.Fatalf("过期分钟仍被计入: %d", total)
	}
}

func TestRuntimeSamplerWindow(t *testing.T) {
	var r runtimeSampler
	var mem runtime.MemStats
	now := time.Unix(1_700_000_000, 0)

	if first := r.snapshot(&mem, now); first.WindowSec != 0 || first.NumCPU <= 0 {
		t.Fatalf("首次采样不应有窗口: %+v", first)
	}

	// 5 次 GC, 最长一次 9ms; 窗口起点之前的那次 (20ms) 不应算进来
	mem.NumGC = 6
	mem.PauseTotalNs = 30e6
	mem.PauseNs[0] = 20e6
	for i, p := range []uint64{1e6, 9e6, 2e6, 3e6, 4e6} {
		mem.PauseNs[1+i] = p
	}
	r.samples[0].numGC = 1
	r.samples[0].pauseNs = 20e6
	got := r.snapshot(&mem, now.Add(15*time.Second))
	if got.WindowSec != 15 || got.GCCount != 5 || got.GCPauseNs != 10e6 || got.GCPauseMaxNs != 9e6 {
		t.Fatalf("增量不对: %+v", got)
	}

	// 持续采样后窗口稳定在 runtimeWindow, 不无限增长
	for i := 2; i <= 20; i++ {
		got = r.snapshot(&mem, now.Add(time.Duration(i)*15*time.Second))
	}
	if got.WindowSec != runtimeWindow.Seconds() {
		t.Fatalf("窗口应为 %v 秒, 实际 %v", runtimeWindow.Seconds(), got.WindowSec)
	}
	if len(r.samples) > 6 {
		t.Fatalf("采样没有裁剪: %d", len(r.samples))
	}
}
