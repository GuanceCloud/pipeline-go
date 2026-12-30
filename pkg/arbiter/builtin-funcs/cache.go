// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"container/list"
	"fmt"
	"strings"
	"sync"
)

const (
	patternCacheShards       = 16
	patternCacheCapacity     = 4096
	maxCachedPatternKeyBytes = 64 << 10
)

type inflightLoad[V any] struct {
	wg  sync.WaitGroup
	val V
	err error
}

type lruEntry[V any] struct {
	key string
	val V
}

type lruShard[V any] struct {
	mu       sync.Mutex
	cap      int
	items    map[string]*list.Element
	order    *list.List
	inflight map[string]*inflightLoad[V]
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

	clonedKey := strings.Clone(key)
	elem := sh.order.PushFront(&lruEntry[V]{key: clonedKey, val: val})
	sh.items[clonedKey] = elem
}

// GetOrLoad returns the cached value for key or coalesces concurrent misses
// through per-shard singleflight. Keys exceeding maxCachedPatternKeyBytes
// bypass the cache so oversized dynamic inputs cannot bloat retained memory.
func (c *shardedLRU[V]) GetOrLoad(key string, load func() (V, error)) (V, error) {
	if len(key) > maxCachedPatternKeyBytes {
		return load()
	}

	sh := c.shardFor(key)
	sh.mu.Lock()
	if sh.items != nil {
		if elem, ok := sh.items[key]; ok {
			sh.order.MoveToFront(elem)
			val := elem.Value.(*lruEntry[V]).val
			sh.mu.Unlock()
			return val, nil
		}
	}
	if sh.inflight == nil {
		sh.inflight = make(map[string]*inflightLoad[V])
	}
	if call, ok := sh.inflight[key]; ok {
		sh.mu.Unlock()
		call.wg.Wait()
		return call.val, call.err
	}

	call := &inflightLoad[V]{}
	call.wg.Add(1)
	sh.inflight[key] = call
	sh.mu.Unlock()

	var (
		val  V
		err  error
		done bool
	)
	defer func() {
		if !done {
			r := recover()
			sh.mu.Lock()
			delete(sh.inflight, key)
			if r != nil {
				call.err = fmt.Errorf("cache loader panic: %v", r)
			} else if call.err == nil {
				call.err = fmt.Errorf("cache loader aborted")
			}
			sh.mu.Unlock()
			call.wg.Done()
			if r != nil {
				panic(r)
			}
		}
	}()

	val, err = load()

	sh.mu.Lock()
	delete(sh.inflight, key)
	if err == nil {
		if sh.items == nil {
			sh.items = make(map[string]*list.Element)
			sh.order = list.New()
		}
		if elem, ok := sh.items[key]; ok {
			sh.order.MoveToFront(elem)
			val = elem.Value.(*lruEntry[V]).val
		} else {
			if sh.order.Len() >= sh.cap {
				if back := sh.order.Back(); back != nil {
					sh.order.Remove(back)
					delete(sh.items, back.Value.(*lruEntry[V]).key)
				}
			}
			clonedKey := strings.Clone(key)
			elem := sh.order.PushFront(&lruEntry[V]{key: clonedKey, val: val})
			sh.items[clonedKey] = elem
		}
	}
	call.val = val
	call.err = err
	sh.mu.Unlock()

	done = true
	call.wg.Done()
	return val, err
}
