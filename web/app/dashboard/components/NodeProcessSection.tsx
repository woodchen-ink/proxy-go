import { formatBytes, formatCount, formatMs, formatPct } from "@/lib/format"
import type { LatencyQuantiles, NodeOverviewRow } from "../node-types"

export function Stat({ label, value, hint }: { label: string; value: string; hint?: string }) {
  return (
    <div>
      <div className="text-sm text-foreground-muted">{label}</div>
      <div className="mt-0.5 text-lg font-semibold tabular-nums">{value}</div>
      {hint && <div className="text-xs text-foreground-subtle">{hint}</div>}
    </div>
  )
}

function LatencyStat({ label, q }: { label: string; q: LatencyQuantiles | undefined }) {
  if (!q || q.count === 0) return <Stat label={label} value="-" hint="暂无样本" />
  return <Stat label={label} value={`${formatMs(q.p50_ms)} / ${formatMs(q.p99_ms)}`} hint={`P95 ${formatMs(q.p95_ms)} · ${formatCount(q.count)} 个样本`} />
}

// NodeProcessSection 节点自身开销: 进程 CPU / 内存 / GC (近 1 分钟) 与小响应延迟分位数 (近 5 分钟)。
// 命中延迟不含回源, 反映节点处理耗时; 回源延迟主要由源站与网络决定
export default function NodeProcessSection({ live }: { live: NodeOverviewRow["live"] }) {
  const p = live?.process
  const l = live?.latency
  const empty = !live ? "节点离线, 没有实时数据" : !p && !l ? "该节点的程序版本还不上报这些指标, 升级后可见" : ""

  return (
    <section className="space-y-3 border-t pt-4">
      <h3 className="text-sm font-semibold">
        进程与延迟 <span className="font-normal text-foreground-subtle">CPU / GC 近 1 分钟, 延迟近 5 分钟 &lt;256KB 的响应</span>
      </h3>
      {empty ? (
        <p className="text-sm text-foreground-muted">{empty}</p>
      ) : (
        <div className="grid grid-cols-2 gap-x-6 gap-y-4 sm:grid-cols-3">
          {p && (
            <>
              <Stat
                label="CPU"
                value={p.window_sec > 0 && p.num_cpu > 0 ? formatPct(p.cpu_cores / p.num_cpu) : "-"}
                hint={p.window_sec > 0 ? `${p.cpu_cores.toFixed(2)} 核 / 共 ${p.num_cpu} 核` : "刚启动, 采样中"}
              />
              <Stat
                label="内存"
                value={formatBytes(p.rss_bytes || p.sys_bytes)}
                hint={`Go 堆 ${formatBytes(p.heap_bytes)} · ${formatCount(p.goroutines)} 协程`}
              />
              <Stat
                label="GC 占 CPU"
                value={p.window_sec > 0 ? formatPct(p.gc_cpu_fraction) : "-"}
                hint={p.gc_per_min > 0 ? `最长暂停 ${formatMs(p.gc_pause_max_ms)} · ${p.gc_per_min.toFixed(1)} 次/分` : "窗口内没有 GC"}
              />
            </>
          )}
          {l && (
            <>
              <LatencyStat label="命中延迟 P50 / P99" q={l.hit} />
              <LatencyStat label="回源延迟 P50 / P99" q={l.origin} />
            </>
          )}
        </div>
      )}
    </section>
  )
}
