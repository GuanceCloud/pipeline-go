// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package arbiter

import (
	"container/list"
	"crypto/sha256"
	"reflect"
	"sync"
	"unsafe"

	sc "github.com/GuanceCloud/pipeline-go/pkg/arbiter/script"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
)

const defaultProgramCacheCap = 1024

type programCacheKey struct {
	options       sc.Options
	name          string
	scriptHash    [32]byte
	scriptLen     int
	fnLen         int
	fnFingerprint uint64
}

type programCacheEntry struct {
	key    programCacheKey
	script *sc.Script
}

// ProgramCache is a bounded, thread-safe LRU cache for compiled Arbiter scripts.
type ProgramCache struct {
	mu       sync.Mutex
	capacity int
	items    map[programCacheKey]*list.Element
	order    *list.List
}

// DefaultProgramCache is used by arbiter.Run unless overridden via WithProgramCache.
var DefaultProgramCache = NewProgramCache(defaultProgramCacheCap)

// NewProgramCache creates a bounded LRU cache for compiled Arbiter programs.
func NewProgramCache(capacity int) *ProgramCache {
	if capacity <= 0 {
		capacity = defaultProgramCacheCap
	}
	return &ProgramCache{
		capacity: capacity,
		items:    make(map[programCacheKey]*list.Element, min(capacity, 64)),
		order:    list.New(),
	}
}

func fingerprintFuncs(fns map[string]*runtimev2.Fn) uint64 {
	if len(fns) == 0 {
		return 0
	}
	// Order-independent mix of (name, Call ptr, CallCheck ptr) so mutated or
	// distinct custom registries never collide with stale compiled programs.
	var xorAcc, sumAcc uint64
	for k, fn := range fns {
		var h uint64 = 14695981039346656037
		for i := 0; i < len(k); i++ {
			h ^= uint64(k[i])
			h *= 1099511628211
		}
		if fn != nil {
			h ^= uint64(reflect.ValueOf(fn).Pointer()) * 0x94d049bb133111eb
			if fn.Call != nil {
				h ^= uint64(reflect.ValueOf(fn.Call).Pointer()) * 0x9e3779b97f4a7c15
			}
			if fn.CallCheck != nil {
				h ^= uint64(reflect.ValueOf(fn.CallCheck).Pointer()) * 0xbf58476d1ce4e5b9
			}
		}
		// Avalanche per-entry hash, then combine with purely commutative ops.
		h ^= h >> 30
		h *= 0xbf58476d1ce4e5b9
		h ^= h >> 27
		h *= 0x94d049bb133111eb
		h ^= h >> 31

		xorAcc ^= h
		sumAcc += h
	}
	return xorAcc ^ (sumAcc * 0x9e3779b97f4a7c15)
}

func makeProgramCacheKey(name, script string, fns map[string]*runtimev2.Fn) programCacheKey {
	return programCacheKey{
		name:          name,
		scriptHash:    sha256.Sum256(unsafe.Slice(unsafe.StringData(script), len(script))),
		scriptLen:     len(script),
		fnLen:         len(fns),
		fnFingerprint: fingerprintFuncs(fns),
	}
}

// GetOrCompile returns a cached compiled script or compiles and inserts it.
func (c *ProgramCache) GetOrCompile(name, script string, fns map[string]*runtimev2.Fn) (*runtimev2.Script, error) {
	s, err := c.getOrCompile(name, script, fns, sc.Options{Legacy: true})
	if err != nil {
		return nil, err
	}
	return s.Legacy, nil
}

func (c *ProgramCache) getOrCompile(name, script string, fns map[string]*runtimev2.Fn, options sc.Options) (*sc.Script, error) {
	if c == nil || c.capacity <= 0 {
		return sc.Compile(name, script, fns, options)
	}

	key := makeProgramCacheKey(name, script, fns)
	key.options = options

	c.mu.Lock()
	if elem, ok := c.items[key]; ok {
		c.order.MoveToFront(elem)
		sc := elem.Value.(*programCacheEntry).script
		c.mu.Unlock()
		return sc, nil
	}
	c.mu.Unlock()

	// Compile outside the lock so concurrent compilations do not block readers.
	sc, err := sc.Compile(name, script, fns, options)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if elem, ok := c.items[key]; ok {
		c.order.MoveToFront(elem)
		return elem.Value.(*programCacheEntry).script, nil
	}

	if c.order.Len() >= c.capacity {
		if back := c.order.Back(); back != nil {
			c.order.Remove(back)
			delete(c.items, back.Value.(*programCacheEntry).key)
		}
	}

	elem := c.order.PushFront(&programCacheEntry{key: key, script: sc})
	c.items[key] = elem
	return sc, nil
}

// Len returns the number of cached programs.
func (c *ProgramCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items)
}

// Clear removes all cached programs.
func (c *ProgramCache) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.items)
	c.order.Init()
}
