package cache

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// 缓存索引落盘: 重启 / 自更新 / 容器重建后恢复 key -> 文件的对应关系, 不必整盘重新回源
//
// 索引只在内存里时, 启动后没有任何 key 指向磁盘上的缓存文件, 只能把它们当孤儿删掉。
// 这里把索引整份写成 <cacheDir>/index.bin (格式见 index_codec.go):
//   - 停服时 (信号退出 / 自更新 exec 前) 保存一次, 正常重启不丢任何条目
//   - 运行中每 indexSaveInterval 检查一次, 条目有增删才保存, 兜底进程被强杀或崩溃
//
// 启动恢复在后台进行, 期间照常服务 (没装回的 key 按未命中回源); 清缓存与保存索引要等恢复结束,
// 否则先清后恢复会把刚清掉的 key 装回来, 恢复到一半保存会用残缺索引盖掉完整的。
// 恢复只接受"文件仍在且未过期"的条目: 清缓存 / 淘汰都会删文件, 所以索引比实际状态旧
// (崩溃前没来得及保存) 时, 已清掉的内容不会被旧索引带回来。索引里没有的文件
// (上次保存之后新写入的) 按孤儿清掉。

const (
	indexFileName     = "index.bin"
	indexTempName     = indexFileName + ".tmp"
	indexSaveInterval = 10 * time.Minute
)

// isReservedFile 缓存目录里不属于缓存内容的文件, 孤儿清扫时跳过
func isReservedFile(name string) bool {
	return name == "config.json" || name == indexFileName || name == indexTempName
}

// SaveIndex 把当前索引写到磁盘 (先写临时文件再改名); 停服时与定时保存共用, 串行执行
func (cm *CacheManager) SaveIndex() error {
	select {
	case <-cm.restoreDone:
	default:
		log.Printf("[Cache] 启动恢复尚未完成, 跳过保存索引 (沿用磁盘上那份): %s", cm.cacheDir)
		return nil
	}
	cm.indexMu.Lock()
	defer cm.indexMu.Unlock()

	start := time.Now()
	changes := cm.indexChanges.Load()
	tmpPath := filepath.Join(cm.cacheDir, indexTempName)
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("create index file: %w", err)
	}
	count, err := cm.writeIndex(f, start)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmpPath, filepath.Join(cm.cacheDir, indexFileName))
	}
	if err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("save index: %w", err)
	}
	cm.indexSaved.Store(changes)
	log.Printf("[Cache] 索引已保存: %s %d 项, 用时 %v", cm.cacheDir, count, time.Since(start).Round(time.Millisecond))
	return nil
}

func (cm *CacheManager) writeIndex(w io.Writer, now time.Time) (count int, err error) {
	iw, err := newIndexWriter(w, now.Unix())
	if err != nil {
		return 0, err
	}
	var e indexEntry
	cm.items.Range(func(k, v interface{}) bool {
		key, item := k.(CacheKey), v.(*CacheItem)
		e = indexEntry{
			URL:             key.URL,
			AcceptHeaders:   key.AcceptHeaders,
			UserAgent:       key.UserAgent,
			Hash:            item.Hash,
			ContentType:     item.ContentType,
			ContentEncoding: item.ContentEncoding,
			Size:            item.Size,
			LastAccess:      item.LastAccess.Unix(),
			CreatedAt:       item.CreatedAt.Unix(),
			AccessCount:     item.AccessCount,
		}
		var written bool
		if written, err = iw.write(&e); written {
			count++
		}
		return err == nil
	})
	if err != nil {
		return count, err
	}
	return count, iw.finish()
}

// restoreFromDisk 恢复索引, 然后清掉临时文件与索引里没有的孤儿文件。
// 与请求并发执行, 所以只清 startedAt 之前写入的文件: 之后出现的是本次运行在写的
// (在途的临时文件, 或刚落盘还没登记进 hashIndex 的缓存文件)。
func (cm *CacheManager) restoreFromDisk(startedAt time.Time) error {
	entries, err := os.ReadDir(cm.cacheDir)
	if err != nil {
		return fmt.Errorf("failed to read cache directory: %v", err)
	}
	files := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		if !e.IsDir() && !isReservedFile(e.Name()) && !strings.HasPrefix(e.Name(), "temp-") {
			files[e.Name()] = struct{}{}
		}
	}

	start := time.Now()
	restored, skipped, err := cm.loadIndex(files)
	if err != nil {
		log.Printf("[Cache] 读取索引出错 (已恢复的部分照常使用): %v", err)
	}
	removed := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || isReservedFile(name) {
			continue
		}
		if _, referenced := cm.hashIndex.Load(name); referenced {
			continue
		}
		if info, err := e.Info(); err != nil || !info.ModTime().Before(startedAt) {
			continue
		}
		if err := os.Remove(filepath.Join(cm.cacheDir, name)); err != nil {
			log.Printf("[Cache] ERR Failed to remove stale file: %s", name)
		} else {
			removed++
		}
	}
	if restored > 0 || skipped > 0 || removed > 0 {
		log.Printf("[Cache] 启动恢复 %s: 恢复 %d 项, 丢弃 %d 项 (过期 / 文件已不在 / 已被新请求写入), 清理孤儿文件 %d 个, 用时 %v",
			cm.cacheDir, restored, skipped, removed, time.Since(start).Round(time.Millisecond))
	}
	return nil
}

// loadIndex 读索引文件, 把文件仍在且未过期的条目装回 items / hashIndex 并记账。
// 同一 hash 的多个 key 共用一个 CacheItem, 与运行时去重后的形态一致。
// 文件截断或损坏时保留已读到的部分, 返回错误供记录。
func (cm *CacheManager) loadIndex(files map[string]struct{}) (restored, skipped int, err error) {
	f, err := os.Open(filepath.Join(cm.cacheDir, indexFileName))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, 0, nil
		}
		return 0, 0, err
	}
	defer f.Close()

	ir, err := newIndexReader(f)
	if err != nil {
		return 0, 0, err
	}
	now := time.Now()
	var e indexEntry
	for {
		if err := ir.next(&e); err != nil {
			if errors.Is(err, io.EOF) {
				return restored, skipped, nil
			}
			return restored, skipped, fmt.Errorf("index entry %d: %w", restored+skipped+1, err)
		}
		lastAccess := time.Unix(e.LastAccess, 0)
		if _, ok := files[e.Hash]; !ok || now.Sub(lastAccess) > cm.maxAge {
			skipped++
			continue
		}
		item := &CacheItem{
			FilePath:        filepath.Join(cm.cacheDir, e.Hash),
			ContentType:     e.ContentType,
			ContentEncoding: e.ContentEncoding,
			Size:            e.Size,
			LastAccess:      lastAccess,
			Hash:            e.Hash,
			CreatedAt:       time.Unix(e.CreatedAt, 0),
			AccessCount:     e.AccessCount,
		}
		if existing, loaded := cm.hashIndex.LoadOrStore(e.Hash, item); loaded {
			item = existing.(*CacheItem)
		} else {
			cm.addFileAccounting(item.Size)
		}
		// 恢复期间新请求可能已经写入同一个 key, 那份更新, 不覆盖
		key := CacheKey{URL: e.URL, AcceptHeaders: e.AcceptHeaders, UserAgent: e.UserAgent}
		if _, exists := cm.items.LoadOrStore(key, item); exists {
			skipped++
			continue
		}
		cm.addItemAccounting(item.Size)
		restored++
	}
}

// startIndexSaver 定时保存索引: 条目自上次保存后有增删才写, 进程被强杀时最多丢最近一个间隔内新增的缓存。
// 只是访问时间变了不触发保存 (停服时那次会带上), 崩溃后个别条目的访问时间偏旧, 至多提前过期。
func (cm *CacheManager) startIndexSaver() {
	go func() {
		ticker := time.NewTicker(indexSaveInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if cm.indexChanges.Load() == cm.indexSaved.Load() {
					continue
				}
				if err := cm.SaveIndex(); err != nil {
					log.Printf("[Cache] 定时保存索引失败: %v", err)
				}
			case <-cm.stopIndex:
				return
			}
		}
	}()
}
