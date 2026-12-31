// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package state

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
)

const (
	// DefaultSumBucketMS is the default sub-bucket granularity (5 minutes = 300,000 ms).
	DefaultSumBucketMS int64 = 5 * 60 * 1000
	// MaxSumBuckets hard-caps the number of fixed sub-buckets in SumWindowState (5m * 288 = 24h).
	MaxSumBuckets int = 288
	// DefaultMaxDedupEntries is the default cap on retained event IDs for dedup in SumWindowState.
	DefaultMaxDedupEntries int = 1024
	// DefaultMaxDistinctMembers is the default exact cardinality cap for ExactDistinctWindowState.
	DefaultMaxDistinctMembers int = 2048
	// MaxWindowEncodedBytes enforces the <= 64 KiB serialized value bound for window states.
	MaxWindowEncodedBytes int = 65536
)

// divEuclid performs Euclidean floor division matching Rust's i64::div_euclid.
// For any b != 0, it satisfies a == divEuclid(a, b)*b + r with 0 <= r < |b|.
func divEuclid(a, b int64) int64 {
	q := a / b
	r := a % b
	if r < 0 {
		if b > 0 {
			q--
		} else {
			q++
		}
	}
	return q
}

// ceilDivPos computes ceil(a / b) for positive a and b without int64 addition overflow.
func ceilDivPos(a, b int64) int64 {
	if a <= 0 || b <= 0 {
		return 0
	}
	return 1 + (a-1)/b
}

// shewhukSum performs exact adaptive floating-point summation (Shewchuk's algorithm)
// so catastrophic cancellation across differently scaled buckets (e.g. 1e16, -1e16, 1)
// is deterministic and accurate to the last bit.
func shewhukSum(vals []float64) float64 {
	var partials []float64
	var special float64
	hasSpecial := false

	for _, x := range vals {
		if math.IsNaN(x) || math.IsInf(x, 0) {
			if !hasSpecial {
				special = x
				hasSpecial = true
			} else {
				special += x
			}
			continue
		}
		if hasSpecial || x == 0 {
			continue
		}
		i := 0
		for _, y := range partials {
			if math.Abs(x) < math.Abs(y) {
				x, y = y, x
			}
			hi := x + y
			if math.IsInf(hi, 0) {
				special = hi
				hasSpecial = true
				break
			}
			lo := y - (hi - x)
			if lo != 0 {
				partials[i] = lo
				i++
			}
			x = hi
		}
		if hasSpecial {
			continue
		}
		partials = append(partials[:i], x)
	}
	if hasSpecial {
		return special
	}
	if len(partials) == 0 {
		return 0
	}
	// Final exact reduction over the non-overlapping expansion.
	var total float64
	for _, p := range partials {
		total += p
	}
	return total
}

// SumWindowState maintains a bounded-memory sliding sum over fixed-size sub-buckets
// with bounded event-ID deduplication.
type SumWindowState struct {
	BucketMS   int64             `json:"bms"`
	NumBuckets int               `json:"nb"`
	Buckets    map[int64]float64 `json:"b,omitempty"`
	SeenEvents map[string]int64  `json:"se,omitempty"`
}

// NewSumWindowState constructs a SumWindowState with bucketMS granularity and numBuckets
// capacity (hard-capped to MaxSumBuckets = 288).
func NewSumWindowState(bucketMS int64, numBuckets int) *SumWindowState {
	if bucketMS <= 0 {
		bucketMS = DefaultSumBucketMS
	}
	if numBuckets <= 0 {
		numBuckets = MaxSumBuckets
	}
	if numBuckets > MaxSumBuckets {
		numBuckets = MaxSumBuckets
	}
	return &SumWindowState{
		BucketMS:   bucketMS,
		NumBuckets: numBuckets,
		Buckets:    make(map[int64]float64),
		SeenEvents: make(map[string]int64),
	}
}

func (s *SumWindowState) normalize() {
	if s.BucketMS <= 0 {
		s.BucketMS = DefaultSumBucketMS
	}
	if s.NumBuckets <= 0 {
		s.NumBuckets = MaxSumBuckets
	}
	if s.NumBuckets > MaxSumBuckets {
		s.NumBuckets = MaxSumBuckets
	}
	if s.Buckets == nil {
		s.Buckets = make(map[int64]float64)
	}
	if s.SeenEvents == nil {
		s.SeenEvents = make(map[string]int64)
	}
}

func (s *SumWindowState) windowBuckets(windowMS int64) int64 {
	maxB := int64(s.NumBuckets)
	if windowMS <= 0 {
		return maxB
	}
	wb := ceilDivPos(windowMS, s.BucketMS)
	if wb < 1 {
		wb = 1
	}
	if wb > maxB {
		wb = maxB
	}
	return wb
}

func (s *SumWindowState) minBucketForRef(refBucket, windowMS int64) int64 {
	wb := s.windowBuckets(windowMS)
	offset := wb - 1
	if refBucket < math.MinInt64+offset {
		return math.MinInt64
	}
	return refBucket - offset
}

// Prune removes buckets and seen event IDs that have aged out of windowMS at nowMS.
func (s *SumWindowState) Prune(nowMS, windowMS int64) {
	s.normalize()
	curBucket := divEuclid(nowMS, s.BucketMS)
	minB := s.minBucketForRef(curBucket, windowMS)
	for b := range s.Buckets {
		if b < minB {
			delete(s.Buckets, b)
		}
	}
	for eid, ts := range s.SeenEvents {
		if divEuclid(ts, s.BucketMS) < minB {
			delete(s.SeenEvents, eid)
		}
	}
}

// Add accumulates delta into the sub-bucket for eventTimeMS if eventID has not already
// been seen and the event has not already expired relative to the active window.
// It returns whether the event was newly added and the updated window sum.
func (s *SumWindowState) Add(eventID string, delta float64, eventTimeMS, windowMS int64, maxDedupEntries int) (added bool, sum float64) {
	s.normalize()
	if maxDedupEntries <= 0 {
		maxDedupEntries = DefaultMaxDedupEntries
	}

	evBucket := divEuclid(eventTimeMS, s.BucketMS)
	refBucket := evBucket
	for b := range s.Buckets {
		if b > refBucket {
			refBucket = b
		}
	}
	minB := s.minBucketForRef(refBucket, windowMS)

	// Prune expired buckets and expired dedup entries relative to the latest active bucket.
	for b := range s.Buckets {
		if b < minB {
			delete(s.Buckets, b)
		}
	}
	for eid, ts := range s.SeenEvents {
		if divEuclid(ts, s.BucketMS) < minB {
			delete(s.SeenEvents, eid)
		}
	}

	// Ignore events that are already outside the current active window.
	if evBucket < minB {
		return false, s.sumBucketsRange(minB, refBucket)
	}

	// Deduplicate by eventID when supplied.
	if eventID != "" {
		if _, exists := s.SeenEvents[eventID]; exists {
			return false, s.sumBucketsRange(minB, refBucket)
		}
		s.SeenEvents[eventID] = eventTimeMS
		s.evictExcessDedup(maxDedupEntries)
	}

	s.Buckets[evBucket] += delta
	return true, s.sumBucketsRange(minB, refBucket)
}

// Sum returns the deterministic sum of all buckets within [minBucket, refBucket]
// for windowMS ending at nowMS, strictly excluding future buckets (> refBucket).
func (s *SumWindowState) Sum(nowMS, windowMS int64) float64 {
	s.normalize()
	curBucket := divEuclid(nowMS, s.BucketMS)
	minB := s.minBucketForRef(curBucket, windowMS)
	return s.sumBucketsRange(minB, curBucket)
}

func (s *SumWindowState) sumBucketsRange(minB, maxB int64) float64 {
	if len(s.Buckets) == 0 {
		return 0
	}
	ids := make([]int64, 0, len(s.Buckets))
	for b := range s.Buckets {
		if b >= minB && b <= maxB {
			ids = append(ids, b)
		}
	}
	if len(ids) == 0 {
		return 0
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	vals := make([]float64, len(ids))
	for i, b := range ids {
		vals[i] = s.Buckets[b]
	}
	return shewhukSum(vals)
}

func (s *SumWindowState) evictExcessDedup(maxEntries int) {
	excess := len(s.SeenEvents) - maxEntries
	if excess <= 0 {
		return
	}
	type dedupEntry struct {
		id string
		ts int64
	}
	entries := make([]dedupEntry, 0, len(s.SeenEvents))
	for id, ts := range s.SeenEvents {
		entries = append(entries, dedupEntry{id: id, ts: ts})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].ts != entries[j].ts {
			return entries[i].ts < entries[j].ts
		}
		return entries[i].id < entries[j].id
	})
	for i := 0; i < excess; i++ {
		delete(s.SeenEvents, entries[i].id)
	}
}

// MarshalBinary encodes SumWindowState as compact JSON enforcing the <= 64 KiB limit.
func (s *SumWindowState) MarshalBinary() ([]byte, error) {
	s.normalize()
	data, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	if len(data) > MaxWindowEncodedBytes {
		return nil, ErrValueTooLarge
	}
	return data, nil
}

// UnmarshalBinary decodes SumWindowState from compact JSON and validates invariants.
func (s *SumWindowState) UnmarshalBinary(data []byte) error {
	if len(data) > MaxWindowEncodedBytes {
		return ErrValueTooLarge
	}
	var decoded SumWindowState
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if decoded.BucketMS <= 0 {
		return fmt.Errorf("arbiter state: invalid sum window bucket_ms %d", decoded.BucketMS)
	}
	if decoded.NumBuckets <= 0 || decoded.NumBuckets > MaxSumBuckets {
		return fmt.Errorf("arbiter state: invalid sum window num_buckets %d (max %d)", decoded.NumBuckets, MaxSumBuckets)
	}
	if decoded.Buckets == nil {
		decoded.Buckets = make(map[int64]float64)
	}
	if decoded.SeenEvents == nil {
		decoded.SeenEvents = make(map[string]int64)
	}
	*s = decoded
	return nil
}

// ExactDistinctWindowState maintains an exact sliding-window distinct member set
// bounded by MaxMembers. When inserting a new member would exceed MaxMembers after
// pruning expired entries, Add returns ErrQuotaExceeded rather than silently downgrading
// to an approximate cardinality estimator.
type ExactDistinctWindowState struct {
	Members    map[string]int64 `json:"m,omitempty"`
	MaxMembers int              `json:"max"`
}

// NewExactDistinctWindowState constructs an ExactDistinctWindowState with the given
// maxMembers hard limit (defaulting to DefaultMaxDistinctMembers = 2048).
func NewExactDistinctWindowState(maxMembers int) *ExactDistinctWindowState {
	if maxMembers <= 0 {
		maxMembers = DefaultMaxDistinctMembers
	}
	return &ExactDistinctWindowState{
		Members:    make(map[string]int64),
		MaxMembers: maxMembers,
	}
}

func (e *ExactDistinctWindowState) normalize() {
	if e.MaxMembers <= 0 {
		e.MaxMembers = DefaultMaxDistinctMembers
	}
	if e.Members == nil {
		e.Members = make(map[string]int64)
	}
}

// Prune removes members whose lastSeenMS has aged out of windowMS at nowMS.
func (e *ExactDistinctWindowState) Prune(nowMS, windowMS int64) {
	e.normalize()
	if windowMS <= 0 {
		return
	}
	winU := uint64(windowMS)
	for member, lastSeenMS := range e.Members {
		if lastSeenMS <= nowMS && uint64(nowMS)-uint64(lastSeenMS) >= winU {
			delete(e.Members, member)
		}
	}
}

// Add inserts or refreshes member at eventTimeMS after pruning expired members.
// If adding a new distinct member would exceed MaxMembers, Add returns ErrQuotaExceeded.
func (e *ExactDistinctWindowState) Add(member string, eventTimeMS, windowMS int64) (int64, error) {
	e.normalize()
	refMS := eventTimeMS
	for _, ts := range e.Members {
		if ts > refMS {
			refMS = ts
		}
	}
	e.Prune(refMS, windowMS)

	// If the incoming event itself is already expired relative to the window horizon, ignore it.
	if windowMS > 0 && eventTimeMS <= refMS && uint64(refMS)-uint64(eventTimeMS) >= uint64(windowMS) {
		return int64(len(e.Members)), nil
	}

	if prevTS, exists := e.Members[member]; exists {
		if eventTimeMS > prevTS {
			e.Members[member] = eventTimeMS
		}
		return int64(len(e.Members)), nil
	}

	if len(e.Members) >= e.MaxMembers {
		return int64(len(e.Members)), ErrQuotaExceeded
	}
	e.Members[member] = eventTimeMS
	return int64(len(e.Members)), nil
}

// Count returns the exact number of non-expired distinct members at nowMS,
// strictly excluding future observations (lastSeenMS > nowMS).
func (e *ExactDistinctWindowState) Count(nowMS, windowMS int64) int64 {
	e.normalize()
	var n int64
	if windowMS <= 0 {
		for _, lastSeenMS := range e.Members {
			if lastSeenMS <= nowMS {
				n++
			}
		}
		return n
	}
	winU := uint64(windowMS)
	for _, lastSeenMS := range e.Members {
		if lastSeenMS > nowMS {
			continue
		}
		if uint64(nowMS)-uint64(lastSeenMS) < winU {
			n++
		}
	}
	return n
}

// MarshalBinary encodes ExactDistinctWindowState as compact JSON enforcing <= 64 KiB.
func (e *ExactDistinctWindowState) MarshalBinary() ([]byte, error) {
	e.normalize()
	data, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	if len(data) > MaxWindowEncodedBytes {
		return nil, ErrValueTooLarge
	}
	return data, nil
}

// UnmarshalBinary decodes ExactDistinctWindowState from compact JSON.
func (e *ExactDistinctWindowState) UnmarshalBinary(data []byte) error {
	if len(data) > MaxWindowEncodedBytes {
		return ErrValueTooLarge
	}
	var decoded ExactDistinctWindowState
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if decoded.MaxMembers <= 0 {
		decoded.MaxMembers = DefaultMaxDistinctMembers
	}
	if decoded.Members == nil {
		decoded.Members = make(map[string]int64)
	}
	*e = decoded
	return nil
}
