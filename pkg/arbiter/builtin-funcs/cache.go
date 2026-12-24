// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"container/list"
	"sync"
)

const (
	patternCacheShards   = 16
	patternCacheCapacity = 4096
)

type lruEntry[V any] struct {
	key string
	val V
}

type lruShard[V any] struct {
	mu    sync.Mutex
	cap   int
	items map[string]*list.Element
	order *list.List
}

// shardedLRU is a lightweight, bounded, concurrency-safe LRU cache with zero
// background goroutines and negligible startup memory footprint.
type shardedLRU[V any] struct {
	shards [patternCacheShards]lruShard[V]
}

func newShardedLRU[V any](totalCapacity int) *shardedLRU[V] {
	if totalCapacity < patternCacheShards {
		totalCapacity = patternCacheShards
	}
	perShard := (totalCapacity + patternCacheShards - 1) / patternCacheShards
	c := &shardedLRU[V]{}
	for i := range c.shards {
		c.shards[i].cap = perShard
	}
	return c
}

func fnv32a(s string) uint32 {
	var h uint32 = 2166136261
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return h
}

func (c *shardedLRU[V]) shardFor(key string) *lruShard[V] {
	return &c.shards[fnv32a(key)&(patternCacheShards-1)]
}

func (c *shardedLRU[V]) Get(key string) (V, bool) {
	sh := c.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	if sh.items == nil {
		var zero V
		return zero, false
	}
	elem, ok := sh.items[key]
	if !ok {
		var zero V
		return zero, false
	}
	sh.order.MoveToFront(elem)
	return elem.Value.(*lruEntry[V]).val, true
}

func (c *shardedLRU[V]) Set(key string, val V) {
	sh := c.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	if sh.items == nil {
		sh.items = make(map[string]*list.Element)
		sh.order = list.New()
	}

	if elem, ok := sh.items[key]; ok {
		elem.Value.(*lruEntry[V]).val = val
		sh.order.MoveToFront(elem)
		return
	}

	if sh.order.Len() >= sh.cap {
		if back := sh.order.Back(); back != nil {
			sh.order.Remove(back)
			delete(sh.items, back.Value.(*lruEntry[V]).key)
		}
	}

	elem := sh.order.PushFront(&lruEntry[V]{key: key, val: val})
	sh.items[key] = elem
}
