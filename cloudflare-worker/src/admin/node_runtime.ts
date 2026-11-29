/**
 * 节点进程指标的派生值: CPU 占用 / GC 开销 / 小响应延迟分位数
 *
 * 节点快照只带原始量 (窗口内的 CPU 秒、GC 次数与暂停、延迟直方图各档计数), 比例与分位数在这里算。
 * 旧版节点的快照没有这两个字段, 对应返回 null。
 */
import type { LatencyHist, NodeSnapshot } from '../hub/protocol';

export interface LatencyQuantiles {
	count: number;
	p50_ms: number;
	p95_ms: number;
	p99_ms: number;
}

// quantileMs 直方图分位数: 定位到累计计数跨过 q 的那一档, 档内线性插值; 落在溢出档时取最后一个上界
function quantileMs(boundsUs: number[], counts: number[], total: number, q: number): number {
	const target = q * total;
	let seen = 0;
	for (let i = 0; i < counts.length; i++) {
		const n = counts[i] ?? 0;
		if (n <= 0) continue;
		if (seen + n >= target) {
			if (i >= boundsUs.length) return boundsUs[boundsUs.length - 1] / 1000;
			const lower = i === 0 ? 0 : boundsUs[i - 1];
			return (lower + ((target - seen) / n) * (boundsUs[i] - lower)) / 1000;
		}
		seen += n;
	}
	return 0;
}

export function quantiles(boundsUs: number[], counts: number[] | undefined): LatencyQuantiles {
	const list = counts ?? [];
	const total = list.reduce((a, b) => a + (b ?? 0), 0);
	if (total <= 0 || boundsUs.length === 0) return { count: 0, p50_ms: 0, p95_ms: 0, p99_ms: 0 };
	return {
		count: total,
		p50_ms: quantileMs(boundsUs, list, total, 0.5),
		p95_ms: quantileMs(boundsUs, list, total, 0.95),
		p99_ms: quantileMs(boundsUs, list, total, 0.99),
	};
}

function deriveLatency(h: LatencyHist | undefined) {
	if (!h || !Array.isArray(h.bounds_us)) return null;
	return {
		window_sec: h.window_sec,
		hit: quantiles(h.bounds_us, h.hit),
		origin: quantiles(h.bounds_us, h.origin),
	};
}

function deriveProcess(s: NodeSnapshot) {
	const r = s.runtime;
	if (!r) return null;
	const w = r.window_sec;
	return {
		num_cpu: r.num_cpu,
		window_sec: w,
		// 占用的核数 (1 = 吃满一个核); 窗口为 0 (刚启动) 时没有可比的采样
		cpu_cores: w > 0 ? r.cpu_sec / w : 0,
		// GC 占进程 CPU 的比例; CPU 取系统记账, GC 是运行时估算, 口径不同故封顶到 1
		gc_cpu_fraction: r.cpu_sec > 0 ? Math.min(1, r.gc_cpu_sec / r.cpu_sec) : 0,
		gc_per_min: w > 0 ? (r.gc_count / w) * 60 : 0,
		gc_pause_avg_ms: r.gc_count > 0 ? r.gc_pause_ns / r.gc_count / 1e6 : 0,
		gc_pause_max_ms: r.gc_pause_max_ns / 1e6,
		rss_bytes: r.rss_bytes,
		sys_bytes: r.sys_bytes,
		heap_bytes: s.memory_bytes,
		goroutines: s.num_goroutine,
	};
}

// deriveNodeRuntime 节点详情用的进程指标与延迟分位数
export function deriveNodeRuntime(s: NodeSnapshot) {
	return { process: deriveProcess(s), latency: deriveLatency(s.latency_hist) };
}
