/** DNS over HTTPS 查询 (Cloudflare 1.1.1.1 的 JSON 接口); Worker 没有 DNS API, 查记录只能走 DoH */

const DOH = 'https://cloudflare-dns.com/dns-query';
const TYPE_TXT = 16;
const TIMEOUT_MS = 5000;

interface DoHAnswer {
	Status: number;
	Answer?: { type: number; data: string }[];
}

// queryTXT 返回该名字下的全部 TXT 记录 (多段字符串已拼接)。名字不存在或没有 TXT 返回空数组;
// 查询本身失败 (超时 / SERVFAIL 等) 抛错, 调用方不能把它当成"没有记录"缓存
export async function queryTXT(name: string): Promise<string[]> {
	const resp = await fetch(`${DOH}?name=${encodeURIComponent(name)}&type=TXT`, {
		headers: { Accept: 'application/dns-json' },
		signal: AbortSignal.timeout(TIMEOUT_MS),
	});
	if (!resp.ok) throw new Error(`doh ${name}: HTTP ${resp.status}`);
	const body = (await resp.json()) as DoHAnswer;
	// 0 NOERROR / 3 NXDOMAIN 是确定的答案, 其余都算没查到
	if (body.Status !== 0 && body.Status !== 3) throw new Error(`doh ${name}: rcode ${body.Status}`);
	// 结果里可能夹着 CNAME 链, 只取 TXT
	return (body.Answer ?? []).filter((a) => a.type === TYPE_TXT).map((a) => joinTXT(a.data));
}

// joinTXT 把 `"part1" "part2"` 形式的多段 TXT 拼回一条, 还原 \" \\ 与 \DDD 转义
function joinTXT(data: string): string {
	const parts = [...data.matchAll(/"((?:[^"\\]|\\.)*)"/g)].map((m) =>
		m[1].replace(/\\(\d{3}|.)/g, (_, c: string) => (c.length === 3 ? String.fromCharCode(Number(c)) : c)),
	);
	return parts.length ? parts.join('') : data;
}
