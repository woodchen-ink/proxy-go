package cache

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"proxy-go/internal/config"
)

var indexTestConfig = &config.CacheConfig{MaxAge: 30, CleanupTick: 5, MaxCacheSize: 1}

// openCache 在给定目录上启动缓存管理器并等启动恢复结束
func openCache(t *testing.T, dir string) *CacheManager {
	t.Helper()
	cm, err := NewCacheManager(dir, indexTestConfig)
	if err != nil {
		t.Fatalf("NewCacheManager() error = %v", err)
	}
	t.Cleanup(cm.Stop)
	<-cm.restoreDone
	return cm
}

// reopen 模拟重启: 保存索引后在同一目录上重新启动
func reopen(t *testing.T, cm *CacheManager) *CacheManager {
	t.Helper()
	if err := cm.SaveIndex(); err != nil {
		t.Fatalf("SaveIndex() error = %v", err)
	}
	return openCache(t, cm.cacheDir)
}

func mustHit(t *testing.T, cm *CacheManager, rawURL, wantBody string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, rawURL, nil)
	item, hit, _ := cm.Get(cm.GenerateCacheKey(req, false), req, false)
	if !hit {
		t.Fatalf("Get(%q) 未命中", rawURL)
	}
	body, err := os.ReadFile(item.FilePath)
	if err != nil || string(body) != wantBody {
		t.Fatalf("Get(%q) 内容 = %q, %v; want %q", rawURL, body, err, wantBody)
	}
}

func isCached(cm *CacheManager, rawURL string) bool {
	req := httptest.NewRequest(http.MethodGet, rawURL, nil)
	_, hit, _ := cm.Get(cm.GenerateCacheKey(req, false), req, false)
	return hit
}

// writeOld 在缓存目录里放一个修改时间早于本次启动的文件
func writeOld(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	return p
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// 重启后缓存照常命中, 四个规模计数与重启前一致 (含同内容多 key 共用一个文件)
func TestIndexSurvivesRestart(t *testing.T) {
	cm := openCache(t, filepath.Join(t.TempDir(), "c"))
	putEntry(t, cm, "http://h/a.js", "aaaa")
	putEntry(t, cm, "http://h/b.js", "bbbbbb")
	putEntry(t, cm, "http://h/a-copy.js", "aaaa")
	assertCounts(t, cm, 3, 14, 2, 10)

	cm2 := reopen(t, cm)
	assertCounts(t, cm2, 3, 14, 2, 10)
	mustHit(t, cm2, "http://h/a.js", "aaaa")
	mustHit(t, cm2, "http://h/b.js", "bbbbbb")
	mustHit(t, cm2, "http://h/a-copy.js", "aaaa")

	// 恢复出来的条目仍能正常清理, 记账成对
	if _, err := cm2.ClearCacheByURL("http://h/b.js"); err != nil {
		t.Fatal(err)
	}
	assertCounts(t, cm2, 2, 8, 1, 4)
}

// 索引里没有的旧文件与旧临时文件被清掉; 索引文件本身与本次启动后写入的文件保留
func TestRestoreSweepsOrphans(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "c")
	cm := openCache(t, dir)
	putEntry(t, cm, "http://h/keep.js", "keep")
	if err := cm.SaveIndex(); err != nil {
		t.Fatal(err)
	}
	orphan := writeOld(t, dir, strings.Repeat("ab", 32))
	oldTemp := writeOld(t, dir, "temp-123")
	fresh := filepath.Join(dir, "temp-inflight")
	future := time.Now().Add(time.Hour) // 等价于"本次启动之后写入"
	if err := os.WriteFile(fresh, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(fresh, future, future); err != nil {
		t.Fatal(err)
	}

	cm2 := openCache(t, dir)
	if exists(orphan) || exists(oldTemp) {
		t.Fatalf("孤儿文件没清掉: orphan=%v temp=%v", exists(orphan), exists(oldTemp))
	}
	if !exists(fresh) || !exists(filepath.Join(dir, indexFileName)) {
		t.Fatalf("不该删的被删了: fresh=%v index=%v", exists(fresh), exists(filepath.Join(dir, indexFileName)))
	}
	mustHit(t, cm2, "http://h/keep.js", "keep")
}

// 过期条目与文件已不在的条目不恢复; 过期条目的文件随孤儿清扫删掉
func TestRestoreDropsExpiredAndMissing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "c")
	cm := openCache(t, dir)
	putEntry(t, cm, "http://h/live.js", "live")
	expiredKey := putEntry(t, cm, "http://h/expired.js", "expired")
	goneKey := putEntry(t, cm, "http://h/gone.js", "gone")

	v, _ := cm.items.Load(expiredKey)
	expired := v.(*CacheItem)
	expired.LastAccess = time.Now().Add(-time.Hour)
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(expired.FilePath, old, old); err != nil {
		t.Fatal(err)
	}
	v, _ = cm.items.Load(goneKey)
	if err := os.Remove(v.(*CacheItem).FilePath); err != nil {
		t.Fatal(err)
	}

	cm2 := reopen(t, cm)
	assertCounts(t, cm2, 1, 4, 1, 4)
	if isCached(cm2, "http://h/expired.js") || isCached(cm2, "http://h/gone.js") {
		t.Fatal("过期或文件已不在的条目被恢复了")
	}
	if exists(expired.FilePath) {
		t.Fatal("过期条目的文件没清掉")
	}
}

// 没有索引 (从旧版本升级) 或索引损坏 / 截断时不崩, 能恢复多少算多少
func TestRestoreWithBadIndex(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "c")
	cm := openCache(t, dir)
	putEntry(t, cm, "http://h/1.js", "one")
	putEntry(t, cm, "http://h/2.js", "two!")
	if err := cm.SaveIndex(); err != nil {
		t.Fatal(err)
	}
	indexPath := filepath.Join(dir, indexFileName)
	full, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}

	// 截断: 丢掉结束标记与最后一个条目的尾部, 前一个条目仍可恢复
	if err := os.WriteFile(indexPath, full[:len(full)-6], 0600); err != nil {
		t.Fatal(err)
	}
	if got := openCache(t, dir).GetStats().TotalItems; got != 1 {
		t.Fatalf("截断的索引应恢复 1 项, 实际 %d", got)
	}

	// 垃圾内容: 一项都不恢复, 剩下的缓存文件按孤儿处理 (修改时间在启动前才会删, 这里只看不崩)
	if err := os.WriteFile(indexPath, []byte("not an index"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := openCache(t, dir).GetStats().TotalItems; got != 0 {
		t.Fatalf("损坏的索引不应恢复出条目, 实际 %d", got)
	}
}

// 恢复期间新请求写入的 key 不被索引里的旧条目覆盖
func TestLoadIndexKeepsLiveKey(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "c")
	cm := openCache(t, dir)
	key := putEntry(t, cm, "http://h/a.js", "old-content")
	if err := cm.SaveIndex(); err != nil {
		t.Fatal(err)
	}
	live := putEntry(t, cm, "http://h/a.js", "new") // 同一个 key 换了内容
	if live != key {
		t.Fatal("测试前提不成立: key 应相同")
	}
	files := map[string]struct{}{}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		files[e.Name()] = struct{}{}
	}
	if _, _, err := cm.loadIndex(files); err != nil {
		t.Fatal(err)
	}
	mustHit(t, cm, "http://h/a.js", "new")
	if got := cm.GetStats().TotalItems; got != 1 {
		t.Fatalf("TotalItems = %d, want 1", got)
	}
}

// 条目没有增删时定时保存跳过; 有增删后计数变化
func TestIndexChangeTracking(t *testing.T) {
	cm := openCache(t, filepath.Join(t.TempDir(), "c"))
	putEntry(t, cm, "http://h/a.js", "a")
	if err := cm.SaveIndex(); err != nil {
		t.Fatal(err)
	}
	if cm.indexChanges.Load() != cm.indexSaved.Load() {
		t.Fatal("保存后应视为无改动")
	}
	mustHit(t, cm, "http://h/a.js", "a") // 只是访问, 不算改动
	if cm.indexChanges.Load() != cm.indexSaved.Load() {
		t.Fatal("命中不应算作索引改动")
	}
	putEntry(t, cm, "http://h/b.js", "b")
	if cm.indexChanges.Load() == cm.indexSaved.Load() {
		t.Fatal("新增条目后应有改动")
	}
}

func TestIndexCodecRoundTrip(t *testing.T) {
	hash := strings.Repeat("0f", 32)
	in := []indexEntry{
		{URL: "/a?x=1", Hash: hash, ContentType: "image/webp", Size: 1 << 40, LastAccess: 1_800_000_000, CreatedAt: 1_700_000_000, AccessCount: 7},
		{URL: "/b", AcceptHeaders: "image/avif", UserAgent: "chrome", Hash: hash, ContentType: "image/webp", ContentEncoding: "br"},
	}
	var buf bytes.Buffer
	iw, err := newIndexWriter(&buf, 123)
	if err != nil {
		t.Fatal(err)
	}
	for i := range in {
		if ok, err := iw.write(&in[i]); !ok || err != nil {
			t.Fatalf("write(%d) = %v, %v", i, ok, err)
		}
	}
	// 写不进格式的条目跳过, 不破坏文件
	if ok, _ := iw.write(&indexEntry{URL: "/bad", Hash: "not-a-sha256"}); ok {
		t.Fatal("非 sha256 哈希应跳过")
	}
	if err := iw.finish(); err != nil {
		t.Fatal(err)
	}

	ir, err := newIndexReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	for i := range in {
		var got indexEntry
		if err := ir.next(&got); err != nil || got != in[i] {
			t.Fatalf("next(%d) = %+v, %v; want %+v", i, got, err, in[i])
		}
	}
	var tail indexEntry
	if err := ir.next(&tail); !errors.Is(err, io.EOF) {
		t.Fatalf("结尾应为 io.EOF, 实际 %v", err)
	}

	// 任意位置截断都应报错而不是当成正常结束
	for cut := 0; cut < buf.Len(); cut++ {
		ir, err := newIndexReader(bytes.NewReader(buf.Bytes()[:cut]))
		for err == nil {
			var e indexEntry
			err = ir.next(&e)
		}
		if errors.Is(err, io.EOF) {
			t.Fatalf("截断到 %d 字节被当成了完整文件", cut)
		}
	}
}
