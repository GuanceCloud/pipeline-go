// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package arbiter

import (
	"container/list"
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"unsafe"

	funcs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	sc "github.com/GuanceCloud/pipeline-go/pkg/arbiter/script"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
)

const defaultProgramCacheCap = 1024

type programCacheKey struct {
	options       sc.Options
	registryVer   uint64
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

type inflightCompile struct {
	wg     sync.WaitGroup
	script *sc.Script
	err    error
}

// ProgramCacheStats summarizes bounded ProgramCache occupancy and cumulative
// hit/miss/eviction counters.
type ProgramCacheStats struct {
	Capacity      int
	Len           int
	Hits          uint64
	Misses        uint64
	Evictions     uint64
	CompileErrors uint64
	Inflight      int
}

// ProgramCache is a bounded, thread-safe LRU cache for compiled Arbiter scripts
// with per-key singleflight coalescing for cold compilations.
type ProgramCache struct {
	mu            sync.Mutex
	capacity      int
	generation    uint64
	hits          uint64
	misses        uint64
	evictions     uint64
	compileErrors uint64
	items         map[programCacheKey]*list.Element
	order         *list.List
	inflight      map[programCacheKey]*inflightCompile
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
		inflight: make(map[programCacheKey]*inflightCompile),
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
	return makeProgramCacheKeyWithOptions(name, script, fns, sc.Options{})
}

func makeProgramCacheKeyWithOptions(name, script string, fns map[string]*runtimev2.Fn, options sc.Options) programCacheKey {
	regVer := options.RegistryVersion
	if !options.Legacy && regVer == 0 {
		regVer = funcs.VMRegistryVersion
	}
	return programCacheKey{
		options:       options,
		registryVer:   regVer,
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

	key := makeProgramCacheKeyWithOptions(name, script, fns, options)

	c.mu.Lock()
	if elem, ok := c.items[key]; ok {
		c.hits++
		c.order.MoveToFront(elem)
		compiled := elem.Value.(*programCacheEntry).script
		c.mu.Unlock()
		return compiled, nil
	}
	c.misses++
	if c.inflight == nil {
		c.inflight = make(map[programCacheKey]*inflightCompile)
	}
	if call, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		call.wg.Wait()
		return call.script, call.err
	}

	call := &inflightCompile{}
	call.wg.Add(1)
	c.inflight[key] = call
	gen := c.generation
	c.mu.Unlock()

	var (
		compiled *sc.Script
		err      error
		done     bool
	)
	defer func() {
		if !done {
			r := recover()
			c.mu.Lock()
			c.compileErrors++
			if c.inflight[key] == call {
				delete(c.inflight, key)
			}
			if r != nil {
				call.err = fmt.Errorf("program compile panic: %v", r)
			} else if call.err == nil {
				call.err = errors.New("program compile aborted")
			}
			c.mu.Unlock()
			call.wg.Done()
			if r != nil {
				panic(r)
			}
		}
	}()

	// Compile outside the lock so concurrent compilations for distinct scripts
	// and cache hits do not block each other.
	compiled, err = sc.Compile(name, script, fns, options)

	c.mu.Lock()
	if c.inflight[key] == call {
		delete(c.inflight, key)
	}
	if err != nil {
		c.compileErrors++
	}
	if err == nil && c.generation == gen {
		if elem, ok := c.items[key]; ok {
			c.order.MoveToFront(elem)
			compiled = elem.Value.(*programCacheEntry).script
		} else {
			if c.order.Len() >= c.capacity {
				if back := c.order.Back(); back != nil {
					c.order.Remove(back)
					delete(c.items, back.Value.(*programCacheEntry).key)
					c.evictions++
				}
			}
			elem := c.order.PushFront(&programCacheEntry{key: key, script: compiled})
			c.items[key] = elem
		}
	}
	call.script = compiled
	call.err = err
	c.mu.Unlock()

	done = true
	call.wg.Done()
	return compiled, err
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

// Stats returns a point-in-time snapshot of cache occupancy and counters.
func (c *ProgramCache) Stats() ProgramCacheStats {
	if c == nil {
		return ProgramCacheStats{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return ProgramCacheStats{
		Capacity:      c.capacity,
		Len:           len(c.items),
		Hits:          c.hits,
		Misses:        c.misses,
		Evictions:     c.evictions,
		CompileErrors: c.compileErrors,
		Inflight:      len(c.inflight),
	}
}

// Clear removes all cached programs.
func (c *ProgramCache) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.items)
	clear(c.inflight)
	c.order.Init()
	c.generation++
}
