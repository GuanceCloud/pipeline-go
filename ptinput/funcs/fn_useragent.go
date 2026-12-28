// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"
	"hash/maphash"
	"maps"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

const (
	uaCacheShards           = 64
	uaCacheCapacity         = 4096
	maxCachedUserAgentBytes = 4096
)

// parsedUserAgent is an immutable value struct holding the 8 parsed fields
// produced by user_agent so cache hits return by value with zero heap
// allocations and zero lock contention.
type parsedUserAgent struct {
	isMobile   bool
	isBot      bool
	os         string
	browser    string
	browserVer string
	engine     string
	engineVer  string
	ua         string
}

type uaCacheEntry struct {
	key  string
	val  parsedUserAgent
	used atomic.Bool
}

type uaCacheShard struct {
	// snap holds an immutable read-only snapshot map for lock-free Get hits.
	// Writers serialize on mu, update items/ring, clone a fresh snapshot, and
	// publish via snap.Store so concurrent readers never acquire any lock or
	// dirty any shared cache line on warm hits.
	snap  atomic.Pointer[map[string]*uaCacheEntry]
	mu    sync.Mutex
	cap   int
	hand  int
	items map[string]*uaCacheEntry
	ring  []*uaCacheEntry
	_     [64]byte // prevent false sharing across shards
}

type shardedReadOnlyUACache struct {
	seed   maphash.Seed
	shards [uaCacheShards]uaCacheShard
}

func newShardedReadOnlyUACache(totalCapacity int) *shardedReadOnlyUACache {
	if totalCapacity < uaCacheShards {
		totalCapacity = uaCacheShards
	}
	perShard := (totalCapacity + uaCacheShards - 1) / uaCacheShards
	c := &shardedReadOnlyUACache{
		seed: maphash.MakeSeed(),
	}
	for i := range c.shards {
		c.shards[i].cap = perShard
	}
	return c
}

func (c *shardedReadOnlyUACache) shardFor(key string) *uaCacheShard {
	return &c.shards[maphash.String(c.seed, key)&(uaCacheShards-1)]
}

func (c *shardedReadOnlyUACache) Get(key string) (parsedUserAgent, bool) {
	sh := c.shardFor(key)
	snap := sh.snap.Load()
	if snap == nil {
		return parsedUserAgent{}, false
	}
	entry, ok := (*snap)[key]
	if !ok {
		return parsedUserAgent{}, false
	}
	if !entry.used.Load() {
		entry.used.Store(true)
	}
	return entry.val, true
}

func (c *shardedReadOnlyUACache) Set(clonedKey string, val parsedUserAgent) {
	sh := c.shardFor(clonedKey)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	if sh.items == nil {
		sh.items = make(map[string]*uaCacheEntry, 16)
	}
	if existing, ok := sh.items[clonedKey]; ok {
		existing.used.Store(true)
		return
	}

	entry := &uaCacheEntry{key: clonedKey, val: val}
	entry.used.Store(true)

	if len(sh.ring) < sh.cap {
		sh.ring = append(sh.ring, entry)
		sh.items[clonedKey] = entry
	} else {
		// Second-chance (Clock) LRU eviction bounded to sh.cap entries.
		for {
			cand := sh.ring[sh.hand]
			if !cand.used.Swap(false) {
				delete(sh.items, cand.key)
				sh.ring[sh.hand] = entry
				sh.items[clonedKey] = entry
				sh.hand++
				if sh.hand >= len(sh.ring) {
					sh.hand = 0
				}
				break
			}
			sh.hand++
			if sh.hand >= len(sh.ring) {
				sh.hand = 0
			}
		}
	}

	// Publish a fresh immutable snapshot map for lock-free concurrent readers.
	nextSnap := maps.Clone(sh.items)
	sh.snap.Store(&nextSnap)
}

var userAgentCache = newShardedReadOnlyUACache(uaCacheCapacity)

func parseUserAgentRaw(str string) parsedUserAgent {
	ua := parseUserAgentBounded(str)
	browserName, browserVer := ua.Browser()
	engineName, engineVer := ua.Engine()
	return parsedUserAgent{
		isMobile:   ua.Mobile(),
		isBot:      ua.Bot(),
		os:         ua.OS(),
		browser:    browserName,
		browserVer: browserVer,
		engine:     engineName,
		engineVer:  engineVer,
		ua:         ua.Platform(),
	}
}

func parseUserAgentCached(str string) parsedUserAgent {
	if len(str) > maxCachedUserAgentBytes {
		return parseUserAgentRaw(str)
	}
	if cached, ok := userAgentCache.Get(str); ok {
		return cached
	}
	// Clone key on cache miss so cached substrings never retain large parent log buffers.
	cloned := strings.Clone(str)
	parsed := parseUserAgentRaw(cloned)
	userAgentCache.Set(cloned, parsed)
	return parsed
}

func UserAgentChecking(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if err := normalizeFuncArgsDeprecated(funcExpr, []string{
		"key", "prefix",
	}, 1); err != nil {
		return runtime.NewRunError(ctx, err.Error(), funcExpr.NamePos)
	}
	if _, err := getKeyName(funcExpr.Param[0]); err != nil {
		return runtime.NewRunError(ctx, err.Error(), funcExpr.Param[0].StartPos())
	}
	if funcExpr.Param[1] != nil {
		switch funcExpr.Param[1].NodeType { //nolint:exhaustive
		case ast.TypeIdentifier, ast.TypeStringLiteral, ast.TypeAttrExpr:
		default:
			return runtime.NewRunError(ctx, fmt.Sprintf(
				"expect StringLiteral or Identifier or AttrExpr, got %s",
				funcExpr.Param[1].NodeType), funcExpr.Param[1].StartPos())
		}
	}
	return nil
}

func UserAgent(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if len(funcExpr.Param) < 1 || funcExpr.Param[0] == nil {
		return runtime.NewRunError(ctx, "parameter key is required", funcExpr.NamePos)
	}
	key, err := getKeyName(funcExpr.Param[0])
	if err != nil {
		return runtime.NewRunError(ctx, err.Error(), funcExpr.Param[0].StartPos())
	}

	prefix := ""
	if len(funcExpr.Param) > 1 && funcExpr.Param[1] != nil {
		prefixVal, dtype, errR := runtime.RunStmt(ctx, funcExpr.Param[1])
		if errR != nil {
			return errR
		}
		if dtype != ast.String {
			return runtime.NewRunError(ctx, "param data type expect string",
				funcExpr.Param[1].StartPos())
		}
		prefix, _ = prefixVal.(string)
	}

	cont, err := ctx.GetKeyConv2Str(key)
	if err != nil {
		l.Debugf("key `%v' not exist, ignored", key)
		return nil //nolint:nilerr
	}

	pt, err := getPoint(ctx.InData())
	if err != nil {
		return nil
	}

	parsed := parseUserAgentCached(cont)

	if prefix == "" {
		pt.Set("isMobile", parsed.isMobile, ast.Bool)
		pt.Set("isBot", parsed.isBot, ast.Bool)
		pt.Set("os", parsed.os, ast.String)
		pt.Set("browser", parsed.browser, ast.String)
		pt.Set("browserVer", parsed.browserVer, ast.String)
		pt.Set("engine", parsed.engine, ast.String)
		pt.Set("engineVer", parsed.engineVer, ast.String)
		pt.Set("ua", parsed.ua, ast.String)
	} else {
		pt.Set(prefix+"isMobile", parsed.isMobile, ast.Bool)
		pt.Set(prefix+"isBot", parsed.isBot, ast.Bool)
		pt.Set(prefix+"os", parsed.os, ast.String)
		pt.Set(prefix+"browser", parsed.browser, ast.String)
		pt.Set(prefix+"browserVer", parsed.browserVer, ast.String)
		pt.Set(prefix+"engine", parsed.engine, ast.String)
		pt.Set(prefix+"engineVer", parsed.engineVer, ast.String)
		pt.Set(prefix+"ua", parsed.ua, ast.String)
	}

	return nil
}
