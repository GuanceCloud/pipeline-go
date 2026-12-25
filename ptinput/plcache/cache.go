// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

// Package plcache implements cache in pipeline
package plcache

import (
	"container/list"
	"errors"
	"sync"
	"time"
)

const DefaultMaxEntries = 100_000

var (
	ErrClosed = errors.New("cache is closed")
	ErrArg    = errors.New("illegal arguments")
)

type cacheItem struct {
	key        string
	value      any
	expiration time.Duration
	circle     int
	slotPos    int
}

type Cache struct {
	mu         sync.RWMutex
	interval   time.Duration
	ticker     *time.Ticker
	slots      []*list.List
	numSlots   int
	tickedPos  int
	maxEntries int
	closed     bool

	// All cache items for fast query
	items map[string]*list.Element

	stopChannel chan struct{}
	stopOnce    sync.Once
}

// NewCache returns a Cache.
func NewCache(interval time.Duration, numSlots int) (*Cache, error) {
	if interval <= 0 || numSlots <= 0 {
		return nil, ErrArg
	}

	return NewCacheWithTicker(interval, numSlots, time.NewTicker(interval))
}

// NewCacheWithTicker returns a Cache with the given ticker.
func NewCacheWithTicker(interval time.Duration, numSlots int, ticker *time.Ticker) (*Cache, error) {
	if interval <= 0 || numSlots <= 0 || ticker == nil {
		return nil, ErrArg
	}

	c := &Cache{
		interval:    interval,
		ticker:      ticker,
		slots:       make([]*list.List, numSlots),
		numSlots:    numSlots,
		tickedPos:   numSlots - 1,
		maxEntries:  DefaultMaxEntries,
		items:       make(map[string]*list.Element),
		stopChannel: make(chan struct{}),
	}
	c.initSlot()
	go c.run()

	return c, nil
}

// SetMaxEntries configures the maximum number of entries retained by the cache.
// Non-positive values reset the bound to DefaultMaxEntries.
func (c *Cache) SetMaxEntries(maxEntries int) {
	if maxEntries <= 0 {
		maxEntries = DefaultMaxEntries
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.maxEntries = maxEntries
	if c.closed {
		return
	}
	for len(c.items) > c.maxEntries {
		c.evictOneLocked()
	}
}

// Len returns the current number of cached entries.
func (c *Cache) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.items)
}

func (c *Cache) initSlot() {
	for i := 0; i < c.numSlots; i++ {
		c.slots[i] = list.New()
	}
}

func (c *Cache) run() {
	for {
		select {
		case <-c.ticker.C:
			c.onTick()
		case <-c.stopChannel:
			c.ticker.Stop()
			return
		}
	}
}

func (c *Cache) onTick() {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return
	}

	c.tickedPos = (c.tickedPos + 1) % c.numSlots
	lst := c.slots[c.tickedPos]
	for e := lst.Front(); e != nil; {
		next := e.Next()
		ci := e.Value.(cacheItem)
		if ci.circle > 0 {
			ci.circle--
			e.Value = ci
			e = next
			continue
		}
		lst.Remove(e)
		delete(c.items, ci.key)
		e = next
	}
}

func (c *Cache) evictOneLocked() {
	limit := c.numSlots
	if limit > 64 {
		limit = 64
	}
	for i := 1; i <= limit; i++ {
		slot := (c.tickedPos + i) % c.numSlots
		if front := c.slots[slot].Front(); front != nil {
			ci := front.Value.(cacheItem)
			c.slots[slot].Remove(front)
			delete(c.items, ci.key)
			return
		}
	}
	for k, elem := range c.items {
		c.removeElement(elem)
		delete(c.items, k)
		return
	}
}

func (c *Cache) removeElement(elem *list.Element) {
	ci, ok := elem.Value.(cacheItem)
	if !ok || ci.slotPos < 0 || ci.slotPos >= len(c.slots) {
		return
	}
	c.slots[ci.slotPos].Remove(elem)
}

func (c *Cache) getPosAndCircle(d time.Duration) (pos, circle int) {
	step := int(d / c.interval)
	if step < 1 {
		step = 1
	}
	pos = (c.tickedPos + step) % c.numSlots
	circle = (step - 1) / c.numSlots

	return
}

func (c *Cache) Get(key string) (any, bool, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.closed {
		return nil, false, ErrClosed
	}

	if elem, exists := c.items[key]; exists {
		item := elem.Value.(cacheItem)

		return item.value, true, nil
	}
	return nil, false, nil
}

func (c *Cache) Set(key string, value any, expiration time.Duration) error {
	if expiration <= 0 {
		return ErrArg
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return ErrClosed
	}

	if expiration < c.interval {
		expiration = c.interval
	}

	pos, circle := c.getPosAndCircle(expiration)
	ci := cacheItem{
		key:        key,
		value:      value,
		expiration: expiration,
		circle:     circle,
		slotPos:    pos,
	}

	if old, ok := c.items[key]; ok {
		c.removeElement(old)
	} else if c.maxEntries > 0 && len(c.items) >= c.maxEntries {
		c.evictOneLocked()
	}

	c.items[key] = c.slots[pos].PushBack(ci)
	return nil
}

func (c *Cache) Stop() {
	c.stopOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.items = nil
		for _, lst := range c.slots {
			if lst != nil {
				lst.Init()
			}
		}
		c.mu.Unlock()
		close(c.stopChannel)
	})
}
