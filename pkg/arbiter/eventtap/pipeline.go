// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package eventtap

import (
	"container/list"
	"context"
	"errors"
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
)

const (
	defaultDedupCapacity        = 100_000
	defaultDedupTTL             = 10 * time.Minute
	defaultQueueCapacity        = 1024
	defaultEnqueueTimeout       = 5 * time.Second
	defaultMaxTrackedPartitions = 65_536
)

var (
	// ErrQueueFull indicates the bounded dispatch queue could not accept an item under backpressure.
	ErrQueueFull = errors.New("arbiter eventtap: dispatch queue full")
	// ErrQueueClosed indicates the dispatch queue has been closed and no longer accepts items.
	ErrQueueClosed = errors.New("arbiter eventtap: dispatch queue closed")
)

// DedupConfig configures the bounded LRU/TTL event-ID deduplicator.
type DedupConfig struct {
	Capacity int
	TTL      time.Duration
	Clock    execctx.Clock
}

// DedupStats summarizes EventDeduplicator occupancy and lifetime counters.
type DedupStats struct {
	Capacity  int    `json:"capacity"`
	Len       int    `json:"len"`
	Hits      uint64 `json:"hits"`
	Misses    uint64 `json:"misses"`
	Evictions uint64 `json:"evictions"`
	Expired   uint64 `json:"expired"`
}

type dedupEntry struct {
	key         string
	expiresAtMS int64 // 0 means no TTL expiration
}

// EventDeduplicator is a thread-safe bounded LRU/TTL cache preventing duplicate
// processing on at-least-once broker redelivery.
type EventDeduplicator struct {
	mu        sync.Mutex
	capacity  int
	ttlMS     int64
	clock     execctx.Clock
	items     map[string]*list.Element
	order     *list.List
	hits      uint64
	misses    uint64
	evictions uint64
	expired   uint64
}

// NewEventDeduplicator creates a bounded LRU/TTL event-ID deduplicator.
func NewEventDeduplicator(cfg DedupConfig) *EventDeduplicator {
	capVal := cfg.Capacity
	if capVal <= 0 {
		capVal = defaultDedupCapacity
	}
	var ttlMS int64
	if cfg.TTL > 0 {
		ttlMS = cfg.TTL.Milliseconds()
		if ttlMS <= 0 {
			ttlMS = 1
		}
	}
	clk := cfg.Clock
	if clk == nil {
		clk = execctx.RealClock{}
	}
	initSize := capVal
	if initSize > 1024 {
		initSize = 1024
	}
	return &EventDeduplicator{
		capacity: capVal,
		ttlMS:    ttlMS,
		clock:    clk,
		items:    make(map[string]*list.Element, initSize),
		order:    list.New(),
	}
}

func (d *EventDeduplicator) resolveNowMS(nowMS int64) int64 {
	if nowMS > 0 {
		return nowMS
	}
	return d.clock.Now().UnixMilli()
}

func (d *EventDeduplicator) computeExpiry(nowMS int64) int64 {
	if d.ttlMS <= 0 {
		return 0
	}
	if nowMS > math.MaxInt64-d.ttlMS {
		return math.MaxInt64
	}
	return nowMS + d.ttlMS
}

// Seen atomically checks whether key was already recorded and unexpired at nowMS.
// Returns true if key is a duplicate; otherwise inserts key and returns false.
// Empty keys are never deduplicated and always return false.
func (d *EventDeduplicator) Seen(key string, nowMS int64) bool {
	return !d.Record(key, nowMS)
}

// Record atomically inserts key if absent or expired at nowMS.
// Returns true when key is newly recorded (fresh event), or false if already seen (duplicate).
// Empty keys are treated as fresh (return true without inserting).
func (d *EventDeduplicator) Record(key string, nowMS int64) bool {
	if key == "" {
		return true
	}
	now := d.resolveNowMS(nowMS)

	d.mu.Lock()
	defer d.mu.Unlock()

	if elem, ok := d.items[key]; ok {
		ent := elem.Value.(*dedupEntry)
		if ent.expiresAtMS == 0 || now < ent.expiresAtMS {
			d.order.MoveToFront(elem)
			d.hits++
			return false
		}
		// Expired: refresh in place and treat as fresh.
		d.expired++
		d.misses++
		ent.expiresAtMS = d.computeExpiry(now)
		d.order.MoveToFront(elem)
		return true
	}

	d.misses++
	d.evictIfNeededLocked(now)
	ent := &dedupEntry{
		key:         key,
		expiresAtMS: d.computeExpiry(now),
	}
	elem := d.order.PushFront(ent)
	d.items[key] = elem
	return true
}

// Contains reports whether key is currently recorded and unexpired at nowMS without mutating LRU order.
func (d *EventDeduplicator) Contains(key string, nowMS int64) bool {
	if key == "" {
		return false
	}
	now := d.resolveNowMS(nowMS)

	d.mu.Lock()
	defer d.mu.Unlock()

	elem, ok := d.items[key]
	if !ok {
		return false
	}
	ent := elem.Value.(*dedupEntry)
	if ent.expiresAtMS > 0 && now >= ent.expiresAtMS {
		return false
	}
	return true
}

// Remove deletes key from the deduplicator (used to roll back tentative claims on backpressure/late drops).
func (d *EventDeduplicator) Remove(key string) bool {
	if key == "" {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	elem, ok := d.items[key]
	if !ok {
		return false
	}
	d.order.Remove(elem)
	delete(d.items, key)
	return true
}

// PurgeExpired removes all expired entries as of nowMS and returns the number purged.
func (d *EventDeduplicator) PurgeExpired(nowMS int64) int {
	if d.ttlMS <= 0 {
		return 0
	}
	now := d.resolveNowMS(nowMS)

	d.mu.Lock()
	defer d.mu.Unlock()

	purged := 0
	for elem := d.order.Back(); elem != nil; {
		prev := elem.Prev()
		ent := elem.Value.(*dedupEntry)
		if ent.expiresAtMS > 0 && now >= ent.expiresAtMS {
			d.order.Remove(elem)
			delete(d.items, ent.key)
			d.expired++
			purged++
		}
		elem = prev
	}
	return purged
}

// Len returns the number of entries currently held in the deduplicator.
func (d *EventDeduplicator) Len() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.items)
}

// Clear removes all tracked entries from the deduplicator.
func (d *EventDeduplicator) Clear() {
	d.mu.Lock()
	defer d.mu.Unlock()
	clear(d.items)
	d.order.Init()
}

// Stats returns a point-in-time snapshot of deduplicator occupancy and counters.
func (d *EventDeduplicator) Stats() DedupStats {
	d.mu.Lock()
	defer d.mu.Unlock()
	return DedupStats{
		Capacity:  d.capacity,
		Len:       len(d.items),
		Hits:      d.hits,
		Misses:    d.misses,
		Evictions: d.evictions,
		Expired:   d.expired,
	}
}

func (d *EventDeduplicator) evictIfNeededLocked(nowMS int64) {
	// Opportunistically reclaim expired entries at the LRU tail first.
	for d.order.Len() >= d.capacity {
		back := d.order.Back()
		if back == nil {
			break
		}
		ent := back.Value.(*dedupEntry)
		d.order.Remove(back)
		delete(d.items, ent.key)
		if ent.expiresAtMS > 0 && nowMS >= ent.expiresAtMS {
			d.expired++
		} else {
			d.evictions++
		}
	}
}

// LatenessStatus classifies an event relative to its partition watermark and AllowedLatenessMS.
type LatenessStatus string

const (
	LatenessOnTime       LatenessStatus = "on_time"
	LatenessLateAccepted LatenessStatus = "late_accepted"
	LatenessLateDropped  LatenessStatus = "late_dropped"
)

// WatermarkDecision captures the classification result of evaluating an event against a partition watermark.
type WatermarkDecision struct {
	PartitionKey      string         `json:"partition_key"`
	Status            LatenessStatus `json:"status"`
	EventTimeMS       int64          `json:"event_time_ms"`
	WatermarkMS       int64          `json:"watermark_ms"`
	AllowedLatenessMS int64          `json:"allowed_lateness_ms"`
	LatenessMS        int64          `json:"lateness_ms"`
}

// PartitionCheckpoint stores resumable watermark, cursor, and lateness counters for one partition.
type PartitionCheckpoint struct {
	PartitionKey         string `json:"partition_key"`
	WatermarkMS          int64  `json:"watermark_ms"`
	Cursor               string `json:"cursor"`
	CommittedWatermarkMS int64  `json:"committed_watermark_ms"`
	CommittedCursor      string `json:"committed_cursor"`
	OnTimeCount          uint64 `json:"on_time_count"`
	LateAcceptedCount    uint64 `json:"late_accepted_count"`
	LateDroppedCount     uint64 `json:"late_dropped_count"`
	UpdatedAtMS          int64  `json:"updated_at_ms"`
}

// WatermarkStats aggregates lateness classification counts across all tracked partitions.
type WatermarkStats struct {
	ActivePartitions int    `json:"active_partitions"`
	OnTime           uint64 `json:"on_time"`
	LateAccepted     uint64 `json:"late_accepted"`
	LateDropped      uint64 `json:"late_dropped"`
}

// WatermarkOption configures a WatermarkGuard.
type WatermarkOption func(*WatermarkGuard)

// WithWatermarkClock attaches a deterministic execctx.Clock for checkpoint timestamps.
func WithWatermarkClock(clock execctx.Clock) WatermarkOption {
	return func(w *WatermarkGuard) {
		if clock != nil {
			w.clock = clock
		}
	}
}

// WithMaxTrackedPartitions caps the number of partition watermarks retained in memory.
func WithMaxTrackedPartitions(maxPartitions int) WatermarkOption {
	return func(w *WatermarkGuard) {
		if maxPartitions > 0 {
			w.maxPartitions = maxPartitions
		}
	}
}

type partitionWatermarkState struct {
	cp          PartitionCheckpoint
	initialized bool
	elem        *list.Element
}

// WatermarkGuard tracks per-partition event-time watermarks, AllowedLatenessMS
// classification, and resumable checkpoint cursors.
type WatermarkGuard struct {
	mu                   sync.Mutex
	defaultAllowedLateMS int64
	maxPartitions        int
	clock                execctx.Clock
	partitions           map[string]*partitionWatermarkState
	order                *list.List // MRU at front, LRU at back for bounded eviction

	totalOnTime       uint64
	totalLateAccepted uint64
	totalLateDropped  uint64
}

// NewWatermarkGuard creates a thread-safe per-partition WatermarkGuard.
func NewWatermarkGuard(defaultAllowedLatenessMS int64, opts ...WatermarkOption) *WatermarkGuard {
	if defaultAllowedLatenessMS < 0 {
		defaultAllowedLatenessMS = 0
	}
	w := &WatermarkGuard{
		defaultAllowedLateMS: defaultAllowedLatenessMS,
		maxPartitions:        defaultMaxTrackedPartitions,
		clock:                execctx.RealClock{},
		partitions:           make(map[string]*partitionWatermarkState),
		order:                list.New(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(w)
		}
	}
	return w
}

// DefaultAllowedLatenessMS returns the guard's default allowed lateness in milliseconds.
func (w *WatermarkGuard) DefaultAllowedLatenessMS() int64 {
	return w.defaultAllowedLateMS
}

// Check peeks at how an event at eventTimeMS would be classified for partitionKey without mutating state.
func (w *WatermarkGuard) Check(partitionKey string, eventTimeMS int64) WatermarkDecision {
	return w.CheckWithLateness(partitionKey, eventTimeMS, -1)
}

// CheckWithLateness peeks at how an event would be classified using allowedLatenessMS (>= 0) or the guard default (< 0).
func (w *WatermarkGuard) CheckWithLateness(partitionKey string, eventTimeMS int64, allowedLatenessMS int64) WatermarkDecision {
	latMS := w.effectiveLateness(allowedLatenessMS)

	w.mu.Lock()
	defer w.mu.Unlock()

	ps := w.partitions[partitionKey]
	if ps == nil || !ps.initialized {
		return WatermarkDecision{
			PartitionKey:      partitionKey,
			Status:            LatenessOnTime,
			EventTimeMS:       eventTimeMS,
			WatermarkMS:       eventTimeMS,
			AllowedLatenessMS: latMS,
		}
	}
	status, lateness, nextWM := classifyEventTime(eventTimeMS, ps.cp.WatermarkMS, latMS)
	return WatermarkDecision{
		PartitionKey:      partitionKey,
		Status:            status,
		EventTimeMS:       eventTimeMS,
		WatermarkMS:       nextWM,
		AllowedLatenessMS: latMS,
		LatenessMS:        lateness,
	}
}

// Observe classifies an event against partitionKey's watermark, updates lateness counters,
// and monotonically advances the partition's observed watermark and cursor when on_time.
func (w *WatermarkGuard) Observe(partitionKey string, eventTimeMS int64, cursor string) WatermarkDecision {
	return w.ObserveWithLateness(partitionKey, eventTimeMS, cursor, -1)
}

// ObserveWithLateness classifies an event using allowedLatenessMS (>= 0) or the guard default (< 0),
// updating counters and advancing the watermark monotonically for on_time events.
func (w *WatermarkGuard) ObserveWithLateness(partitionKey string, eventTimeMS int64, cursor string, allowedLatenessMS int64) WatermarkDecision {
	latMS := w.effectiveLateness(allowedLatenessMS)
	nowMS := w.clock.Now().UnixMilli()

	w.mu.Lock()
	defer w.mu.Unlock()

	ps := w.getOrCreateLocked(partitionKey)
	var status LatenessStatus
	var lateness int64
	var nextWM int64

	if !ps.initialized {
		ps.initialized = true
		status = LatenessOnTime
		nextWM = eventTimeMS
		ps.cp.WatermarkMS = eventTimeMS
		if cursor != "" {
			ps.cp.Cursor = cursor
		}
	} else {
		status, lateness, nextWM = classifyEventTime(eventTimeMS, ps.cp.WatermarkMS, latMS)
		if status == LatenessOnTime {
			ps.cp.WatermarkMS = nextWM
			if cursor != "" {
				ps.cp.Cursor = cursor
			}
		}
	}

	switch status {
	case LatenessOnTime:
		ps.cp.OnTimeCount++
		w.totalOnTime++
	case LatenessLateAccepted:
		ps.cp.LateAcceptedCount++
		w.totalLateAccepted++
	case LatenessLateDropped:
		ps.cp.LateDroppedCount++
		w.totalLateDropped++
	}
	ps.cp.UpdatedAtMS = nowMS

	return WatermarkDecision{
		PartitionKey:      partitionKey,
		Status:            status,
		EventTimeMS:       eventTimeMS,
		WatermarkMS:       ps.cp.WatermarkMS,
		AllowedLatenessMS: latMS,
		LatenessMS:        lateness,
	}
}

// RecordAccepted records an event that has already passed intake gating and been
// accepted into the dispatch queue, advancing the partition watermark monotonically
// when on_time or counting it as late_accepted if a concurrent event raised the watermark.
func (w *WatermarkGuard) RecordAccepted(partitionKey string, eventTimeMS int64, cursor string, allowedLatenessMS int64) WatermarkDecision {
	latMS := w.effectiveLateness(allowedLatenessMS)
	nowMS := w.clock.Now().UnixMilli()

	w.mu.Lock()
	defer w.mu.Unlock()

	ps := w.getOrCreateLocked(partitionKey)
	var status LatenessStatus
	var lateness int64

	if !ps.initialized || eventTimeMS >= ps.cp.WatermarkMS {
		ps.initialized = true
		status = LatenessOnTime
		ps.cp.WatermarkMS = eventTimeMS
		if cursor != "" {
			ps.cp.Cursor = cursor
		}
		ps.cp.OnTimeCount++
		w.totalOnTime++
	} else {
		status = LatenessLateAccepted
		if ps.cp.WatermarkMS > 0 && eventTimeMS < math.MinInt64+ps.cp.WatermarkMS {
			lateness = math.MaxInt64
		} else {
			lateness = ps.cp.WatermarkMS - eventTimeMS
		}
		ps.cp.LateAcceptedCount++
		w.totalLateAccepted++
	}
	ps.cp.UpdatedAtMS = nowMS

	return WatermarkDecision{
		PartitionKey:      partitionKey,
		Status:            status,
		EventTimeMS:       eventTimeMS,
		WatermarkMS:       ps.cp.WatermarkMS,
		AllowedLatenessMS: latMS,
		LatenessMS:        lateness,
	}
}

// RecordLateDropped increments late-drop counters for partitionKey without modifying its watermark.
func (w *WatermarkGuard) RecordLateDropped(partitionKey string, eventTimeMS int64, allowedLatenessMS int64) WatermarkDecision {
	latMS := w.effectiveLateness(allowedLatenessMS)
	nowMS := w.clock.Now().UnixMilli()

	w.mu.Lock()
	defer w.mu.Unlock()

	ps := w.getOrCreateLocked(partitionKey)
	var lateness int64
	if ps.initialized && eventTimeMS < ps.cp.WatermarkMS {
		if ps.cp.WatermarkMS > 0 && eventTimeMS < math.MinInt64+ps.cp.WatermarkMS {
			lateness = math.MaxInt64
		} else {
			lateness = ps.cp.WatermarkMS - eventTimeMS
		}
	}
	ps.cp.LateDroppedCount++
	w.totalLateDropped++
	ps.cp.UpdatedAtMS = nowMS

	return WatermarkDecision{
		PartitionKey:      partitionKey,
		Status:            LatenessLateDropped,
		EventTimeMS:       eventTimeMS,
		WatermarkMS:       ps.cp.WatermarkMS,
		AllowedLatenessMS: latMS,
		LatenessMS:        lateness,
	}
}

// CommitCheckpoint monotonically records a durably committed watermark and resumable cursor for partitionKey.
func (w *WatermarkGuard) CommitCheckpoint(partitionKey string, watermarkMS int64, cursor string) {
	nowMS := w.clock.Now().UnixMilli()

	w.mu.Lock()
	defer w.mu.Unlock()

	ps := w.getOrCreateLocked(partitionKey)
	if !ps.initialized || watermarkMS > ps.cp.WatermarkMS {
		ps.initialized = true
		ps.cp.WatermarkMS = watermarkMS
	}
	if watermarkMS >= ps.cp.CommittedWatermarkMS {
		ps.cp.CommittedWatermarkMS = watermarkMS
		if cursor != "" {
			ps.cp.CommittedCursor = cursor
			ps.cp.Cursor = cursor
		}
	}
	ps.cp.UpdatedAtMS = nowMS
}

// RestoreCheckpoint loads a previously persisted PartitionCheckpoint so processing can resume after restart.
func (w *WatermarkGuard) RestoreCheckpoint(cp PartitionCheckpoint) {
	if cp.PartitionKey == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	ps := w.getOrCreateLocked(cp.PartitionKey)
	wm := cp.WatermarkMS
	if cp.CommittedWatermarkMS > wm {
		wm = cp.CommittedWatermarkMS
	}
	if !ps.initialized || wm >= ps.cp.WatermarkMS {
		ps.initialized = true
		ps.cp.WatermarkMS = wm
	}
	if cp.CommittedWatermarkMS >= ps.cp.CommittedWatermarkMS {
		ps.cp.CommittedWatermarkMS = cp.CommittedWatermarkMS
	}
	cur := cp.CommittedCursor
	if cur == "" {
		cur = cp.Cursor
	}
	if cur != "" {
		ps.cp.Cursor = cur
		if cp.CommittedCursor != "" {
			ps.cp.CommittedCursor = cp.CommittedCursor
		}
	}
	if cp.UpdatedAtMS > ps.cp.UpdatedAtMS {
		ps.cp.UpdatedAtMS = cp.UpdatedAtMS
	}
}

// Checkpoint returns the current checkpoint snapshot for partitionKey.
func (w *WatermarkGuard) Checkpoint(partitionKey string) (PartitionCheckpoint, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	ps, ok := w.partitions[partitionKey]
	if !ok {
		return PartitionCheckpoint{}, false
	}
	return ps.cp, true
}

// AllCheckpoints returns all tracked partition checkpoints sorted by PartitionKey.
func (w *WatermarkGuard) AllCheckpoints() []PartitionCheckpoint {
	w.mu.Lock()
	defer w.mu.Unlock()

	out := make([]PartitionCheckpoint, 0, len(w.partitions))
	for _, ps := range w.partitions {
		out = append(out, ps.cp)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].PartitionKey < out[j].PartitionKey
	})
	return out
}

// Stats returns aggregate lateness classification metrics across all partitions.
func (w *WatermarkGuard) Stats() WatermarkStats {
	w.mu.Lock()
	defer w.mu.Unlock()
	return WatermarkStats{
		ActivePartitions: len(w.partitions),
		OnTime:           w.totalOnTime,
		LateAccepted:     w.totalLateAccepted,
		LateDropped:      w.totalLateDropped,
	}
}

func (w *WatermarkGuard) effectiveLateness(override int64) int64 {
	if override >= 0 {
		return override
	}
	return w.defaultAllowedLateMS
}

func (w *WatermarkGuard) getOrCreateLocked(partitionKey string) *partitionWatermarkState {
	if ps, ok := w.partitions[partitionKey]; ok {
		w.order.MoveToFront(ps.elem)
		return ps
	}
	for len(w.partitions) >= w.maxPartitions {
		back := w.order.Back()
		if back == nil {
			break
		}
		evicted := back.Value.(*partitionWatermarkState)
		w.order.Remove(back)
		delete(w.partitions, evicted.cp.PartitionKey)
	}
	ps := &partitionWatermarkState{
		cp: PartitionCheckpoint{PartitionKey: partitionKey},
	}
	ps.elem = w.order.PushFront(ps)
	w.partitions[partitionKey] = ps
	return ps
}

func classifyEventTime(eventTimeMS, curWatermarkMS, allowedLatenessMS int64) (status LatenessStatus, latenessMS int64, nextWatermarkMS int64) {
	if eventTimeMS >= curWatermarkMS {
		return LatenessOnTime, 0, eventTimeMS
	}
	// Event is behind watermark: compute lateness safely without int64 overflow.
	if curWatermarkMS > 0 && eventTimeMS < math.MinInt64+curWatermarkMS {
		latenessMS = math.MaxInt64
	} else {
		latenessMS = curWatermarkMS - eventTimeMS
	}
	if latenessMS <= allowedLatenessMS {
		return LatenessLateAccepted, latenessMS, curWatermarkMS
	}
	return LatenessLateDropped, latenessMS, curWatermarkMS
}

// BackpressurePolicy controls how the bounded dispatch queue reacts when full.
type BackpressurePolicy string

const (
	// BackpressureDrop immediately drops the incoming item without returning an error.
	BackpressureDrop BackpressurePolicy = "drop"
	// BackpressureBlock waits up to EnqueueTimeout (or ctx cancellation) for space before dropping with ErrQueueFull.
	BackpressureBlock BackpressurePolicy = "block"
	// BackpressureReject immediately rejects the incoming item with ErrQueueFull.
	BackpressureReject BackpressurePolicy = "reject"
)

// Valid reports whether p is a canonical BackpressurePolicy.
func (p BackpressurePolicy) Valid() bool {
	switch p {
	case BackpressureDrop, BackpressureBlock, BackpressureReject:
		return true
	default:
		return false
	}
}

// QueueConfig configures a bounded BackpressureQueue.
type QueueConfig struct {
	Capacity       int
	Policy         BackpressurePolicy
	EnqueueTimeout time.Duration
}

// BackpressureQueue is a bounded, close-safe dispatch queue supporting drop, block,
// and reject backpressure policies with lock-free depth and drop counters.
type BackpressureQueue[T any] struct {
	ch             chan T
	policy         BackpressurePolicy
	enqueueTimeout time.Duration

	closeMu   sync.RWMutex
	closed    bool
	closeCh   chan struct{}
	producers sync.WaitGroup

	enqueued atomic.Uint64
	dropped  atomic.Uint64
}

// NewBackpressureQueue constructs a bounded BackpressureQueue.
func NewBackpressureQueue[T any](cfg QueueConfig) *BackpressureQueue[T] {
	capVal := cfg.Capacity
	if capVal <= 0 {
		capVal = defaultQueueCapacity
	}
	policy := cfg.Policy
	if !policy.Valid() {
		policy = BackpressureDrop
	}
	timeout := cfg.EnqueueTimeout
	if policy == BackpressureBlock && timeout <= 0 {
		timeout = defaultEnqueueTimeout
	}
	return &BackpressureQueue[T]{
		ch:             make(chan T, capVal),
		policy:         policy,
		enqueueTimeout: timeout,
		closeCh:        make(chan struct{}),
	}
}

// Enqueue attempts to place item into the bounded queue according to the configured BackpressurePolicy.
// Returns (true, nil) if enqueued.
// Under BackpressureDrop when full, returns (false, nil).
// Under BackpressureReject when full, returns (false, ErrQueueFull).
// Under BackpressureBlock when timeout expires or ctx cancels, returns (false, ErrQueueFull) or (false, ctx.Err()).
func (q *BackpressureQueue[T]) Enqueue(ctx context.Context, item T) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		q.dropped.Add(1)
		return false, err
	}

	q.closeMu.RLock()
	if q.closed {
		q.closeMu.RUnlock()
		return false, ErrQueueClosed
	}
	q.producers.Add(1)
	q.closeMu.RUnlock()
	defer q.producers.Done()

	// Fast non-blocking path avoids timer allocation in the common case.
	select {
	case q.ch <- item:
		q.enqueued.Add(1)
		return true, nil
	default:
	}

	switch q.policy {
	case BackpressureDrop:
		q.dropped.Add(1)
		return false, nil

	case BackpressureReject:
		q.dropped.Add(1)
		return false, ErrQueueFull

	case BackpressureBlock:
		if err := ctx.Err(); err != nil {
			q.dropped.Add(1)
			return false, err
		}
		var timer *time.Timer
		var timerCh <-chan time.Time
		if q.enqueueTimeout > 0 {
			timer = time.NewTimer(q.enqueueTimeout)
			defer timer.Stop()
			timerCh = timer.C
		}
		select {
		case q.ch <- item:
			q.enqueued.Add(1)
			return true, nil
		case <-q.closeCh:
			return false, ErrQueueClosed
		case <-ctx.Done():
			q.dropped.Add(1)
			return false, ctx.Err()
		case <-timerCh:
			q.dropped.Add(1)
			return false, ErrQueueFull
		}

	default:
		q.dropped.Add(1)
		return false, ErrQueueFull
	}
}

// Chan returns the receive-only channel drained by consumers until Close completes.
func (q *BackpressureQueue[T]) Chan() <-chan T { return q.ch }

// Len returns the current number of items buffered in the queue.
func (q *BackpressureQueue[T]) Len() int { return len(q.ch) }

// Cap returns the configured queue capacity.
func (q *BackpressureQueue[T]) Cap() int { return cap(q.ch) }

// Enqueued returns the total number of items successfully enqueued.
func (q *BackpressureQueue[T]) Enqueued() uint64 { return q.enqueued.Load() }

// Dropped returns the total number of items dropped or rejected due to backpressure.
func (q *BackpressureQueue[T]) Dropped() uint64 { return q.dropped.Load() }

// Policy returns the queue's BackpressurePolicy.
func (q *BackpressureQueue[T]) Policy() BackpressurePolicy { return q.policy }

// Closed reports whether Close has been initiated.
func (q *BackpressureQueue[T]) Closed() bool {
	q.closeMu.RLock()
	defer q.closeMu.RUnlock()
	return q.closed
}

// Close stops accepting new items, wakes any blocked producers, waits for active
// Enqueue calls to exit, and closes the underlying channel for graceful consumer drain.
func (q *BackpressureQueue[T]) Close() {
	q.closeMu.Lock()
	if q.closed {
		q.closeMu.Unlock()
		return
	}
	q.closed = true
	close(q.closeCh)
	q.closeMu.Unlock()

	q.producers.Wait()
	close(q.ch)
}

// Stats provides point-in-time observability counters for the event tap pipeline and dispatcher.
type Stats struct {
	Received            uint64 `json:"received"`
	Matched             uint64 `json:"matched"`
	FilteredOut         uint64 `json:"filtered_out"`
	DedupDropped        uint64 `json:"dedup_dropped"`
	LateAccepted        uint64 `json:"late_accepted"`
	LateDropped         uint64 `json:"late_dropped"`
	BackpressureDropped uint64 `json:"backpressure_dropped"`
	Executed            uint64 `json:"executed"`
	Failed              uint64 `json:"failed"`
	SignalsEmitted      uint64 `json:"signals_emitted"`
	TriggersEmitted     uint64 `json:"triggers_emitted"`
	EntityEnriched      uint64 `json:"entity_enriched"`
	EntityEnrichErrors  uint64 `json:"entity_enrich_errors"`
	QueueDepth          int    `json:"queue_depth"`
	QueueCapacity       int    `json:"queue_capacity"`
}

type atomicStats struct {
	received            atomic.Uint64
	matched             atomic.Uint64
	filteredOut         atomic.Uint64
	dedupDropped        atomic.Uint64
	lateAccepted        atomic.Uint64
	lateDropped         atomic.Uint64
	backpressureDropped atomic.Uint64
	executed            atomic.Uint64
	failed              atomic.Uint64
	signalsEmitted      atomic.Uint64
	triggersEmitted     atomic.Uint64
	entityEnriched      atomic.Uint64
	entityEnrichErrors  atomic.Uint64
}

func (s *atomicStats) snapshot(queueDepth, queueCap int) Stats {
	return Stats{
		Received:            s.received.Load(),
		Matched:             s.matched.Load(),
		FilteredOut:         s.filteredOut.Load(),
		DedupDropped:        s.dedupDropped.Load(),
		LateAccepted:        s.lateAccepted.Load(),
		LateDropped:         s.lateDropped.Load(),
		BackpressureDropped: s.backpressureDropped.Load(),
		Executed:            s.executed.Load(),
		Failed:              s.failed.Load(),
		SignalsEmitted:      s.signalsEmitted.Load(),
		TriggersEmitted:     s.triggersEmitted.Load(),
		EntityEnriched:      s.entityEnriched.Load(),
		EntityEnrichErrors:  s.entityEnrichErrors.Load(),
		QueueDepth:          queueDepth,
		QueueCapacity:       queueCap,
	}
}
