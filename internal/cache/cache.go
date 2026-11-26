// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

// Package cache is a small in-memory LRU cache whose entries expire after a
// TTL. The gateway uses it to answer identical chat completions without
// calling the model again.
package cache

import (
	"container/list"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"sync"
	"time"
)

type item struct {
	key string
	val []byte
	at  time.Time
}

// Cache is safe for concurrent use.
type Cache struct {
	max int
	ttl time.Duration
	now func() time.Time

	mu    sync.Mutex
	order *list.List // front is the most recently used
	items map[string]*list.Element
}

// New returns a cache holding at most maxEntries values for ttl each.
func New(maxEntries int, ttl time.Duration, now func() time.Time) *Cache {
	return &Cache{max: maxEntries, ttl: ttl, now: now, order: list.New(), items: map[string]*list.Element{}}
}

// Get returns a copy of the value for key if it is present and fresh.
func (c *Cache) Get(key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return nil, false
	}
	it := el.Value.(*item)
	if c.now().Sub(it.at) >= c.ttl {
		c.order.Remove(el)
		delete(c.items, key)
		return nil, false
	}
	c.order.MoveToFront(el)
	return append([]byte(nil), it.val...), true
}

// Put stores a copy of val under key, evicting the least recently used
// entry when the cache is full.
func (c *Cache) Put(key string, val []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	it := &item{key: key, val: append([]byte(nil), val...), at: c.now()}
	if el, ok := c.items[key]; ok {
		el.Value = it
		c.order.MoveToFront(el)
		return
	}
	c.items[key] = c.order.PushFront(it)
	for c.order.Len() > c.max {
		last := c.order.Back()
		c.order.Remove(last)
		delete(c.items, last.Value.(*item).key)
	}
}

// Len returns the number of entries, fresh or not.
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}

// Key hashes parts into a cache key. Each part is length-prefixed, so
// different splits of the same bytes give different keys.
func Key(parts ...[]byte) string {
	h := sha256.New()
	var n [8]byte
	for _, p := range parts {
		binary.BigEndian.PutUint64(n[:], uint64(len(p)))
		h.Write(n[:])
		h.Write(p)
	}
	return hex.EncodeToString(h.Sum(nil))
}
