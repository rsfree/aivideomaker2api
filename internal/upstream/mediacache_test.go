package upstream

import (
	"testing"
	"time"
)

func TestMediaCacheHitAndTTL(t *testing.T) {
	c := NewMediaCache(4, 1<<20, time.Minute, 1<<20)
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }

	if _, ok := c.Get("u1"); ok {
		t.Fatal("empty cache must miss")
	}
	c.Put("u1", []byte("abc"))
	buf, ok := c.Get("u1")
	if !ok || string(buf) != "abc" {
		t.Fatalf("Get = %q, %v; want abc, true", buf, ok)
	}
	now = now.Add(2 * time.Minute)
	if _, ok := c.Get("u1"); ok {
		t.Fatal("expired entry must miss")
	}
	if items, bytes, _, _ := c.Stats(); items != 0 || bytes != 0 {
		t.Fatalf("expired entry must be removed, got items=%d bytes=%d", items, bytes)
	}
}

func TestMediaCacheEvictsLRUOnItemLimit(t *testing.T) {
	c := NewMediaCache(2, 1<<20, time.Minute, 1<<20)
	c.Put("a", []byte("1"))
	c.Put("b", []byte("2"))
	// 命中 a ⇒ a 变最近使用，b 成为最旧
	if _, ok := c.Get("a"); !ok {
		t.Fatal("a must hit")
	}
	c.Put("c", []byte("3"))
	if _, ok := c.Get("b"); ok {
		t.Fatal("b must be evicted (LRU)")
	}
	if _, ok := c.Get("a"); !ok {
		t.Fatal("a must survive")
	}
	if _, ok := c.Get("c"); !ok {
		t.Fatal("c must be present")
	}
}

func TestMediaCacheEvictsOnByteLimitAndSkipsOversize(t *testing.T) {
	c := NewMediaCache(10, 10, time.Minute, 8)
	c.Put("big", make([]byte, 9)) // 超过单件 8B 上限 → 不缓存
	if _, ok := c.Get("big"); ok {
		t.Fatal("oversize item must not be cached")
	}
	c.Put("a", make([]byte, 6))
	c.Put("b", make([]byte, 6)) // 总字节 12 > 10 ⇒ 淘汰最旧的 a
	if _, ok := c.Get("a"); ok {
		t.Fatal("a must be evicted by byte limit")
	}
	if _, ok := c.Get("b"); !ok {
		t.Fatal("b must stay")
	}
	if _, bytes, _, _ := c.Stats(); bytes != 6 {
		t.Fatalf("bytes = %d, want 6", bytes)
	}
}

func TestMediaCacheNilSafe(t *testing.T) {
	var c *MediaCache
	if _, ok := c.Get("x"); ok {
		t.Fatal("nil cache must miss")
	}
	c.Put("x", []byte("y")) // 不得 panic
	if items, bytes, _, _ := c.Stats(); items != 0 || bytes != 0 {
		t.Fatalf("nil cache stats = %d/%d", items, bytes)
	}
}
