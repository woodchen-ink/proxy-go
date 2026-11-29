/**
 * BIMI 品牌标识 /bimi/<发件域名>[.svg]?selector=
 *
 * 查 <selector>._bimi.<域名> 的 TXT (没有再查组织域), 取 l= 指向的 SVG 原样返回; 发件域名的 DMARC 必须是
 * quarantine / reject 且 pct=100, 否则不出图。响应头 X-Bimi-Status: ok | no-record | no-dmarc | declined | bad-logo | error。
 *
 * 与客户端 (czlmail) 的约定: 200 + SVG = 有标识; 404 = 确认没有 (客户端缓存 1 天); 其余 (502 等) = 暂时失败, 客户端不缓存。
 * 所以 DNS 查询或源站出错一律回 502, 绝不能回 404。
 *
 * 服务端不知道某封邮件是否通过 DMARC: 客户端只应在该邮件 DMARC 通过且 From 域名对齐时请求, 否则伪造邮件会配上正牌标识。
 * 不校验 VMC 证书 (a=), 比 Gmail / Apple 宽松: 只发布了 BIMI 记录的域名也会出图。
 * SVG 可以带脚本: 含脚本 / 事件属性 / 外链的一律按 bad-logo 拒收; 响应另带 CSP sandbox 兜底 (节点转发会剥掉上游 CSP,
 * 再按 Content-Type 给 SVG 补上自己的沙箱 CSP, 见 internal/service/headers.go)。Cloudflare Images 不接受 SVG 输入, 不转位图。
 */
import { queryTXT } from '../lib/doh';

const HIT_TTL = 86400;
const MISS_TTL = 6 * 3600;
// 规范建议 SVG 不超过 32KB, 实际有略超的, 放宽一倍
const MAX_SVG_BYTES = 64 * 1024;
const LOGO_TIMEOUT_MS = 8000;
// 缓存键带版本号: 判定规则或响应格式变了就换版本, 让旧结果整体失效
const CACHE_PREFIX = '/__bimi/v1';

type Status = 'ok' | 'no-record' | 'no-dmarc' | 'declined' | 'bad-logo' | 'error';

export async function handleBimi(request: Request, ctx: ExecutionContext, url: URL): Promise<Response> {
	if (request.method !== 'GET' && request.method !== 'HEAD') {
		return new Response('Method Not Allowed', { status: 405, headers: { Allow: 'GET, HEAD' } });
	}
	const head = request.method === 'HEAD';
	const domain = normalizeDomain(url.pathname.slice('/bimi/'.length).replace(/\.svg$/i, ''));
	const selector = (url.searchParams.get('selector') ?? 'default').toLowerCase();
	if (!domain || !/^[a-z0-9_-]{1,63}(\.[a-z0-9_-]{1,63}){0,3}$/.test(selector)) {
		return textResponse(400, 'invalid domain or selector', 'error', 'no-store', head);
	}

	const cache = caches.default;
	const key = new Request(`${url.origin}${CACHE_PREFIX}/${selector}/${domain}`);
	const hit = await cache.match(key);
	if (hit) return head ? new Response(null, hit) : hit;

	let res: Response;
	try {
		res = await resolve(domain, selector);
	} catch (err) {
		// DNS 或源站临时故障不缓存, 否则会把有标识的域名按"没有"挡一整个缓存周期
		console.error('bimi lookup failed', domain, err);
		return textResponse(502, 'lookup failed', 'error', 'no-store', head);
	}
	ctx.waitUntil(cache.put(key, res.clone()));
	return head ? new Response(null, res) : res;
}

async function resolve(domain: string, selector: string): Promise<Response> {
	const org = orgDomain(domain);
	const [logo, enforced] = await Promise.all([findLogo(domain, org, selector), dmarcEnforced(domain, org)]);
	if (logo === null) return miss('no-record');
	if (!enforced) return miss('no-dmarc');
	if (logo === '') return miss('declined');
	return fetchLogo(logo);
}

// findLogo 返回 l= 的地址; 记录存在但 l= 为空 (域名声明不出标识) 返回 '', 没有记录返回 null
async function findLogo(domain: string, org: string, selector: string): Promise<string | null> {
	let rec = pickRecord(await queryTXT(`${selector}._bimi.${domain}`), 'BIMI1');
	if (!rec && org !== domain) rec = pickRecord(await queryTXT(`${selector}._bimi.${org}`), 'BIMI1');
	if (!rec) return null;
	// 早期草案允许 l= 写逗号分隔的多个地址, 取第一个
	return (rec.get('l') ?? '').split(',')[0].trim();
}

// dmarcEnforced 发件域名的 DMARC 是否为 quarantine / reject 且覆盖全部邮件; 子域没有记录时按组织域的 sp (缺省 p) 判断
async function dmarcEnforced(domain: string, org: string): Promise<boolean> {
	let policy: string | undefined;
	let rec = pickRecord(await queryTXT(`_dmarc.${domain}`), 'DMARC1');
	if (rec) {
		policy = rec.get('p');
	} else if (org !== domain) {
		rec = pickRecord(await queryTXT(`_dmarc.${org}`), 'DMARC1');
		policy = rec?.get('sp') ?? rec?.get('p');
	}
	if (!rec) return false;
	const pct = rec.get('pct');
	if (pct !== undefined && pct !== '100') return false;
	return policy?.toLowerCase() === 'quarantine' || policy?.toLowerCase() === 'reject';
}

async function fetchLogo(location: string): Promise<Response> {
	let u: URL;
	try {
		u = new URL(location);
	} catch {
		return miss('bad-logo');
	}
	if (u.protocol !== 'https:') return miss('bad-logo');

	const resp = await fetch(u.toString(), {
		headers: { Accept: 'image/svg+xml' },
		redirect: 'follow',
		signal: AbortSignal.timeout(LOGO_TIMEOUT_MS),
	});
	if (resp.status >= 500) {
		await resp.body?.cancel();
		throw new Error(`logo ${u.host}: HTTP ${resp.status}`);
	}
	if (!resp.ok || new URL(resp.url).protocol !== 'https:') {
		await resp.body?.cancel();
		return miss('bad-logo');
	}
	const body = await readLimited(resp, MAX_SVG_BYTES);
	if (!body || !isSafeSVG(new TextDecoder().decode(body))) return miss('bad-logo');

	return new Response(body, {
		headers: {
			'Content-Type': 'image/svg+xml',
			'Cache-Control': `public, max-age=${HIT_TTL}`,
			// 直接在浏览器打开时禁止脚本与外链; 当 <img> 渲染不受影响
			'Content-Security-Policy': "default-src 'none'; style-src 'unsafe-inline'; sandbox",
			'X-Content-Type-Options': 'nosniff',
			'Access-Control-Allow-Origin': '*',
			'X-Bimi-Status': 'ok',
		},
	});
}

// readLimited 读完响应体, 超过上限返回 null (源站可能不给 Content-Length)
async function readLimited(resp: Response, limit: number): Promise<Uint8Array | null> {
	if (!resp.body) return null;
	const reader = resp.body.getReader();
	const chunks: Uint8Array[] = [];
	let size = 0;
	for (;;) {
		const { done, value } = await reader.read();
		if (done) break;
		size += value.byteLength;
		if (size > limit) {
			await reader.cancel();
			return null;
		}
		chunks.push(value);
	}
	const out = new Uint8Array(size);
	let offset = 0;
	for (const c of chunks) {
		out.set(c, offset);
		offset += c.byteLength;
	}
	return out;
}

// isSafeSVG 根元素必须是 svg, 且没有可执行或外链的内容 (SVG Tiny PS 本就不允许): 脚本 / foreignObject / on* 事件属性 /
// 指向文档外的 href / 实体声明 (可在属性值里拼出 javascript:)。与客户端校验口径一致, 免得回 200 后客户端又丢弃
function isSafeSVG(text: string): boolean {
	if (/<(script|foreignObject)[\s>/]/i.test(text)) return false;
	if (/\son[a-z]+\s*=/i.test(text) || /\bhref\s*=\s*["']\s*(?!#)/i.test(text) || /<!ENTITY/i.test(text)) return false;
	return /^﻿?\s*(<\?xml[^>]*\?>\s*)?(<!--[\s\S]*?-->\s*|<!DOCTYPE[^>]*>\s*)*<svg[\s>]/i.test(text);
}

function miss(status: Status): Response {
	return textResponse(404, 'no BIMI logo', status, `public, max-age=${MISS_TTL}`);
}

function textResponse(code: number, text: string, status: Status, cacheControl: string, head = false): Response {
	return new Response(head ? null : text, {
		status: code,
		headers: {
			'Content-Type': 'text/plain; charset=utf-8',
			'Cache-Control': cacheControl,
			'Access-Control-Allow-Origin': '*',
			'X-Bimi-Status': status,
		},
	});
}

// pickRecord 取以 v=<version> 开头的唯一一条记录的标签; 没有或多于一条都按没有记录处理 (BIMI / DMARC 规范一致)
function pickRecord(records: string[], version: string): Map<string, string> | null {
	const hits = records.map(parseTags).filter((t) => t.get('v')?.toUpperCase() === version);
	return hits.length === 1 ? hits[0] : null;
}

function parseTags(record: string): Map<string, string> {
	const tags = new Map<string, string>();
	for (const part of record.split(';')) {
		const i = part.indexOf('=');
		if (i > 0) tags.set(part.slice(0, i).trim().toLowerCase(), part.slice(i + 1).trim());
	}
	return tags;
}

// normalizeDomain 转小写并把中文域名转成 punycode; 不是合法主机名 (含 IP) 返回 null
function normalizeDomain(raw: string): string | null {
	let s: string;
	try {
		s = decodeURIComponent(raw).trim().replace(/\.$/, '');
	} catch {
		return null;
	}
	if (!s || s.length > 253 || /[/\\\s@:?#[\]]/.test(s)) return null;
	let host: string;
	try {
		host = new URL(`https://${s}/`).hostname;
	} catch {
		return null;
	}
	if (/^[\d.]+$/.test(host)) return null;
	return /^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9-]{2,63}$/.test(host) ? host : null;
}

// 不带公共后缀表的组织域近似: 二级是常见通用标签 (com.cn / co.uk ...) 时取三级, 否则取二级; 判错只会多查或少查一层
const GENERIC_SLD = new Set(['com', 'net', 'org', 'gov', 'edu', 'ac', 'co', 'or', 'ne', 'go', 'gob', 'mil', 'nom', 'ltd', 'plc']);

function orgDomain(domain: string): string {
	const labels = domain.split('.');
	if (labels.length <= 2) return domain;
	const n = labels[labels.length - 1].length === 2 && GENERIC_SLD.has(labels[labels.length - 2]) ? 3 : 2;
	return labels.slice(-n).join('.');
}
