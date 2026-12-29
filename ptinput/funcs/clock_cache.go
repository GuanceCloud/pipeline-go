// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package funcs

import (
	"sync"
	"sync/atomic"
)

type clockCacheSlot[V any] struct {
	key  string
	val  V
	used uint32
}

// boundedClockCache is a concurrency-safe bounded cache using second-chance
// (Clock) eviction instead of whole-map flushes, preventing thundering-herd
// recompilation spikes when active keys exceed capacity.
type boundedClockCache[V any] struct {
	mu      sync.RWMutex
	maxSize int
	entries map[string]int
	slots   []clockCacheSlot[V]
	hand    int
}

func newBoundedClockCache[V any](maxSize int) *boundedClockCache[V] {
	if maxSize <= 0 {
		maxSize = 64
	}
	return &boundedClockCache[V]{
		maxSize: maxSize,
		entries: make(map[string]int, 32),
	}
}

func (c *boundedClockCache[V]) Len() int {
	c.mu.RLock()
	n := len(c.entries)
	c.mu.RUnlock()
	return n
}

func (c *boundedClockCache[V]) Get(key string) (V, bool) {
	c.mu.RLock()
	idx, ok := c.entries[key]
	if !ok {
		c.mu.RUnlock()
		var zero V
		return zero, false
	}
	val := c.slots[idx].val
	if atomic.LoadUint32(&c.slots[idx].used) == 0 {
		atomic.StoreUint32(&c.slots[idx].used, 1)
	}
	c.mu.RUnlock()
	return val, true
}

// Put inserts key/val if absent and returns the canonical cached value.
func (c *boundedClockCache[V]) Put(key string, val V) V {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.entries == nil {
		c.entries = make(map[string]int, 32)
	}
	if idx, ok := c.entries[key]; ok {
		atomic.StoreUint32(&c.slots[idx].used, 1)
		return c.slots[idx].val
	}
	if len(c.slots) < c.maxSize {
		idx := len(c.slots)
		c.slots = append(c.slots, clockCacheSlot[V]{key: key, val: val, used: 1})
		c.entries[key] = idx
		return val
	}

	// Second-chance (Clock) eviction.
	for {
		slot := &c.slots[c.hand]
		if atomic.SwapUint32(&slot.used, 0) == 0 {
			delete(c.entries, slot.key)
			slot.key = key
			slot.val = val
			atomic.StoreUint32(&slot.used, 1)
			c.entries[key] = c.hand
			c.hand++
			if c.hand >= len(c.slots) {
				c.hand = 0
			}
			return val
		}
		c.hand++
		if c.hand >= len(c.slots) {
			c.hand = 0
		}
	}
}
