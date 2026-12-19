package upstream

import (
	"container/list"
	"sync"
	"time"
)

// MediaCache 是有界的「参考文件 URL → 字节」缓存。
//
// 为什么需要：参考图/视频链接被大量复用 —— 生产统计（2026-12-19，36h 窗口）1002 次
// 媒体引用只对应 372 个不同 URL，**71% 的引用落在被重复使用的 URL 上**（最多的一条
// 被引用 45 次）。而这类 URL 在腾讯 EdgeOne 上：海外边缘一旦缓存未命中，就要回源国内
// COS，跨境回源偶发 10s 超时并返回 HTTP 522。每次下载都是一次回源赌博，命中本地缓存
// 则完全绕开这条链路（首次成功下载后，后续同 URL 的请求 0ms 返回）。
//
// 有界性（防止内存失控，本进程常驻内存只有几十 MB）：
//   - 条目数上限 maxItems、总字节上限 maxBytes（LRU 淘汰）、TTL 过期；
//   - 单件超过 maxItem 的对象**不缓存**（参考视频动辄几十 MB，缓存它只会挤掉一堆小图）。
//
// 并发安全；零值不可用，必须经 NewMediaCache 构造。返回的切片是共享只读的，
// 调用方不得原地修改。
type MediaCache struct {
	mu       sync.Mutex
	maxItems int
	maxBytes int64
	maxItem  int64
	ttl      time.Duration
	entries  map[string]*list.Element
	lru      *list.List // front = 最近使用
	bytes    int64
	now      func() time.Time

	hits   uint64
	misses uint64
}

type mediaCacheItem struct {
	key       string
	data      []byte
	expiresAt time.Time
}

// NewMediaCache 建一个有界缓存。参数 <=0 时按安全默认值兜底
// （条目 128 / 64MiB / TTL 1h / 单件 8MiB）。
func NewMediaCache(maxItems int, maxBytes int64, ttl time.Duration, maxItem int64) *MediaCache {
	if maxItems <= 0 {
		maxItems = 128
	}
	if maxBytes <= 0 {
		maxBytes = 64 << 20
	}
	if ttl <= 0 {
		ttl = time.Hour
	}
	if maxItem <= 0 || maxItem > maxBytes {
		maxItem = maxBytes
	}
	return &MediaCache{
		maxItems: maxItems,
		maxBytes: maxBytes,
		maxItem:  maxItem,
		ttl:      ttl,
		entries:  make(map[string]*list.Element),
		lru:      list.New(),
		now:      time.Now,
	}
}

// Get 返回缓存副本；过期条目顺手删除。
func (m *MediaCache) Get(key string) ([]byte, bool) {
	if m == nil {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	el, ok := m.entries[key]
	if !ok {
		m.misses++
		return nil, false
	}
	item := el.Value.(*mediaCacheItem)
	if m.now().After(item.expiresAt) {
		m.removeElement(el)
		m.misses++
		return nil, false
	}
	m.lru.MoveToFront(el)
	m.hits++
	return item.data, true
}

// Put 写入缓存（单件超过上限时忽略）。
func (m *MediaCache) Put(key string, data []byte) {
	if m == nil || len(data) == 0 || int64(len(data)) > m.maxItem {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if el, ok := m.entries[key]; ok {
		item := el.Value.(*mediaCacheItem)
		m.bytes += int64(len(data) - len(item.data))
		item.data = data
		item.expiresAt = now.Add(m.ttl)
		m.lru.MoveToFront(el)
		m.evictLocked()
		return
	}
	item := &mediaCacheItem{key: key, data: data, expiresAt: now.Add(m.ttl)}
	m.entries[key] = m.lru.PushFront(item)
	m.bytes += int64(len(data))
	m.evictLocked()
}

// evictLocked 先清过期，再按 LRU 从尾部淘汰到满足字节/条目上限。
func (m *MediaCache) evictLocked() {
	now := m.now()
	for el := m.lru.Back(); el != nil; {
		prev := el.Prev()
		if now.After(el.Value.(*mediaCacheItem).expiresAt) {
			m.removeElement(el)
		}
		el = prev
	}
	for (m.bytes > m.maxBytes || m.lru.Len() > m.maxItems) && m.lru.Len() > 0 {
		m.removeElement(m.lru.Back())
	}
}

func (m *MediaCache) removeElement(el *list.Element) {
	item := el.Value.(*mediaCacheItem)
	m.bytes -= int64(len(item.data))
	delete(m.entries, item.key)
	m.lru.Remove(el)
}

// Stats 返回当前条目数 / 字节数 / 命中与未命中计数（面板与测试用）。
func (m *MediaCache) Stats() (items int, bytes int64, hits, misses uint64) {
	if m == nil {
		return 0, 0, 0, 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lru.Len(), m.bytes, m.hits, m.misses
}
