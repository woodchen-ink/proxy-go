package metrics

import (
	"sync"
	"sync/atomic"
	"time"
)

// 延迟直方图: 近 5 分钟小响应的耗时分布, 缓存命中与回源分开, 随实时快照推给中控算分位数
//
// 只收 < bigTransferBytes 的响应: 节点记录的耗时含响应体写完, 大文件的耗时是下载时间
// (归下载速度统计), 小响应的耗时才反映处理开销。命中的请求不回源, 它的分位数就是节点
// 自身 (查索引 + 读盘 + 写回) 的耗时; 回源的分位数主要由源站与网络决定。
// 只上报各档原始计数, 分位数由中控在合并后的计数上算。

const (
	latencyHistMinutes = 5 // 统计窗口 (分钟), 含当前分钟
	latencyHistSlots   = latencyHistMinutes + 1
)

// latencyHistBoundsUs 各档上界 (微秒), 约 1.5 倍等比; 末尾另有一个溢出档
var latencyHistBoundsUs = [...]int64{
	100, 150, 250, 400, 600,
	1_000, 1_500, 2_500, 4_000, 6_000,
	10_000, 15_000, 25_000, 40_000, 60_000,
	100_000, 150_000, 250_000, 400_000, 600_000,
	1_000_000, 1_500_000, 2_500_000, 4_000_000, 6_000_000,
	10_000_000, 15_000_000, 30_000_000, 60_000_000,
}

const latencyHistBuckets = len(latencyHistBoundsUs) + 1

const (
	latencyClassHit = iota
	latencyClassOrigin
	latencyClassCount
)

type latencyHistSlot struct {
	minute int64 // 自纪元的分钟序号; 0 表示未占用
	counts [latencyClassCount][latencyHistBuckets]atomic.Int64
}

// LatencyHist 快照里的延迟直方图 (原始计数)
type LatencyHist struct {
	BoundsUs  []int64 `json:"bounds_us"`  // 各档上界, 计数比它多一个溢出档
	WindowSec int     `json:"window_sec"` // 统计窗口
	Hit       []int64 `json:"hit"`        // 缓存命中
	Origin    []int64 `json:"origin"`     // 回源
}

type latencyHistogram struct {
	mu    sync.Mutex // 只在换槽时加锁
	slots [latencyHistSlots]latencyHistSlot
}

func latencyBucketIndex(d time.Duration) int {
	us := d.Microseconds()
	for i, bound := range latencyHistBoundsUs {
		if us < bound {
			return i
		}
	}
	return len(latencyHistBoundsUs)
}

func (h *latencyHistogram) record(now time.Time, cacheHit bool, d time.Duration) {
	minute := now.Unix() / 60
	s := &h.slots[int(minute%latencyHistSlots)]
	if atomic.LoadInt64(&s.minute) != minute {
		h.mu.Lock()
		if atomic.LoadInt64(&s.minute) != minute {
			for c := range s.counts {
				for i := range s.counts[c] {
					s.counts[c][i].Store(0)
				}
			}
			atomic.StoreInt64(&s.minute, minute)
		}
		h.mu.Unlock()
	}
	class := latencyClassOrigin
	if cacheHit {
		class = latencyClassHit
	}
	s.counts[class][latencyBucketIndex(d)].Add(1)
}

// snapshot 合并窗口内各分钟槽的计数
func (h *latencyHistogram) snapshot(now time.Time) LatencyHist {
	out := LatencyHist{
		BoundsUs:  latencyHistBoundsUs[:],
		WindowSec: latencyHistMinutes * 60,
		Hit:       make([]int64, latencyHistBuckets),
		Origin:    make([]int64, latencyHistBuckets),
	}
	cur := now.Unix() / 60
	for minute := cur - latencyHistMinutes + 1; minute <= cur; minute++ {
		s := &h.slots[int(minute%latencyHistSlots)]
		if atomic.LoadInt64(&s.minute) != minute {
			continue
		}
		for i := 0; i < latencyHistBuckets; i++ {
			out.Hit[i] += s.counts[latencyClassHit][i].Load()
			out.Origin[i] += s.counts[latencyClassOrigin][i].Load()
		}
	}
	return out
}
