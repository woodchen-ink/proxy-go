package metrics

import (
	"runtime"
	rtmetrics "runtime/metrics"
	"sync"
	"time"
)

// 进程级运行指标: CPU / 内存 / GC, 随实时快照推给中控, 用来判断节点自身开销 (与回源耗时无关)
//
// CPU 与 GC 是累计量, 这里保留近 1 分钟的采样, 上报"最新 - 窗口起点"的差值与窗口长度,
// 占用率由中控按 cpu_sec / window_sec 算, 不在节点上算派生值。

const runtimeWindow = time.Minute

// RuntimeStats 快照里的进程级指标; 累计类字段都是 window_sec 窗口内的增量
type RuntimeStats struct {
	NumCPU       int     `json:"num_cpu"`         // GOMAXPROCS (容器内按 cgroup 配额)
	WindowSec    float64 `json:"window_sec"`      // 增量对应的窗口; 0 表示刚启动, 还没有可比的采样
	CPUSec       float64 `json:"cpu_sec"`         // 进程 CPU 时间 (用户态 + 内核态)
	GCCPUSec     float64 `json:"gc_cpu_sec"`      // 其中 GC 占用的 CPU 时间 (运行时估算)
	GCCount      uint32  `json:"gc_count"`        // GC 次数
	GCPauseNs    uint64  `json:"gc_pause_ns"`     // STW 暂停总时长
	GCPauseMaxNs uint64  `json:"gc_pause_max_ns"` // 单次最长 STW 暂停
	RSSBytes     uint64  `json:"rss_bytes"`       // 进程常驻内存; 取不到 (非 Linux) 为 0
	SysBytes     uint64  `json:"sys_bytes"`       // Go 运行时向系统申请的内存
}

type runtimeSample struct {
	at       time.Time
	cpuSec   float64
	gcCPUSec float64
	numGC    uint32
	pauseNs  uint64
}

type runtimeSampler struct {
	mu      sync.Mutex
	samples []runtimeSample // 按时间升序, samples[0] 是窗口起点
}

const (
	metricCPUTotal = "/cpu/classes/total:cpu-seconds"
	metricCPUIdle  = "/cpu/classes/idle:cpu-seconds"
	metricCPUGC    = "/cpu/classes/gc/total:cpu-seconds"
)

// readRuntimeCPU 读运行时估算的 CPU 时间: 进程已用 (总可用 - 空闲) 与 GC 占用
func readRuntimeCPU() (usedSec, gcSec float64) {
	s := []rtmetrics.Sample{{Name: metricCPUTotal}, {Name: metricCPUIdle}, {Name: metricCPUGC}}
	rtmetrics.Read(s)
	val := func(i int) float64 {
		if s[i].Value.Kind() != rtmetrics.KindFloat64 {
			return 0
		}
		return s[i].Value.Float64()
	}
	return val(0) - val(1), val(2)
}

// maxPauseSince 取第 fromGC 次之后各次 GC 的最长暂停; PauseNs 是 256 项环形缓冲,
// 最近一次在 [(NumGC+255)%256]
func maxPauseSince(mem *runtime.MemStats, fromGC uint32) uint64 {
	n := mem.NumGC - fromGC
	if n > uint32(len(mem.PauseNs)) {
		n = uint32(len(mem.PauseNs))
	}
	var max uint64
	for i := uint32(0); i < n; i++ {
		if p := mem.PauseNs[(mem.NumGC-i+255)%256]; p > max {
			max = p
		}
	}
	return max
}

// snapshot 采一次样并返回相对窗口起点的增量; mem 由调用方读好 (ReadMemStats 会 STW, 不重复读)
func (r *runtimeSampler) snapshot(mem *runtime.MemStats, now time.Time) RuntimeStats {
	usedSec, gcSec := readRuntimeCPU()
	if sec, ok := processCPUSeconds(); ok {
		usedSec = sec // 系统记账比运行时估算准 (含阻塞系统调用里的内核态时间)
	}
	cur := runtimeSample{at: now, cpuSec: usedSec, gcCPUSec: gcSec, numGC: mem.NumGC, pauseNs: mem.PauseTotalNs}

	r.mu.Lock()
	r.samples = append(r.samples, cur)
	// 窗口起点取"距今不超过 runtimeWindow 的最早一个"; 只剩当前这一个时没有增量可算
	for len(r.samples) > 2 && now.Sub(r.samples[1].at) >= runtimeWindow {
		r.samples = r.samples[1:]
	}
	base := r.samples[0]
	r.mu.Unlock()

	out := RuntimeStats{
		NumCPU:   runtime.GOMAXPROCS(0),
		RSSBytes: processRSSBytes(),
		SysBytes: mem.Sys,
	}
	window := now.Sub(base.at).Seconds()
	if window <= 0 {
		return out
	}
	out.WindowSec = window
	out.CPUSec = nonNegative(cur.cpuSec - base.cpuSec)
	out.GCCPUSec = nonNegative(cur.gcCPUSec - base.gcCPUSec)
	out.GCCount = cur.numGC - base.numGC
	out.GCPauseNs = cur.pauseNs - base.pauseNs
	out.GCPauseMaxNs = maxPauseSince(mem, base.numGC)
	return out
}

func nonNegative(v float64) float64 {
	if v < 0 {
		return 0
	}
	return v
}
