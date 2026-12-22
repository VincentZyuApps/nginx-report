package main

import (
	"container/list"
	"sync"
)

// lruCache 是按估算字节成本淘汰的加权 LRU，替代 0.3.0 的“超 96 个全清空”。
// 淘汰回调在锁外执行，避免死锁；put 返回被淘汰条目。
type lruCache struct {
	mu       sync.Mutex
	maxBytes int64
	ll       *list.List
	elems    map[string]*list.Element
}

type lruEntry struct {
	key   string
	bytes int64
	value interface{}
}

func newLRU(maxBytes int64) *lruCache {
	return &lruCache{maxBytes: maxBytes, ll: list.New(), elems: map[string]*list.Element{}}
}

func (c *lruCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.elems)
}

func (c *lruCache) get(key string) (interface{}, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.elems[key]; ok {
		c.ll.MoveToFront(el)
		return el.Value.(*lruEntry).value, true
	}
	return nil, false
}

// put 插入或更新；超出预算时从队尾淘汰，返回被淘汰的 (key, value) 列表。
func (c *lruCache) put(key string, value interface{}, bytes int64) []evicted {
	c.mu.Lock()
	if bytes <= 0 {
		bytes = 1
	}
	if el, ok := c.elems[key]; ok {
		ent := el.Value.(*lruEntry)
		c.ll.MoveToFront(el)
		ent.bytes = bytes
		ent.value = value
	} else {
		c.elems[key] = c.ll.PushFront(&lruEntry{key: key, bytes: bytes, value: value})
	}
	var out []evicted
	for c.ll.Len() > 1 && c.sizeLocked() > c.maxBytes {
		back := c.ll.Back()
		if back == nil {
			break
		}
		ent := back.Value.(*lruEntry)
		if ent.key == key || c.ll.Len() == 1 {
			break // 至少保留刚放入的条目
		}
		c.ll.Remove(back)
		delete(c.elems, ent.key)
		out = append(out, evicted{key: ent.key, value: ent.value})
	}
	c.mu.Unlock()
	return out
}

func (c *lruCache) remove(key string) (interface{}, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.elems[key]; ok {
		ent := c.ll.Remove(el).(*lruEntry)
		delete(c.elems, ent.key)
		return ent.value, true
	}
	return nil, false
}

func (c *lruCache) sizeLocked() (n int64) {
	for el := c.ll.Front(); el != nil; el = el.Next() {
		n += el.Value.(*lruEntry).bytes
	}
	return n
}

type evicted struct {
	key   string
	value interface{}
}
