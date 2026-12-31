package modeling

import (
	"encoding/json"
	"fmt"
	"math"
	"math/bits"
	"sort"
	"unicode/utf8"
)

const (
	DefaultMaxCategoryEntries = 128
	MaxAllowedCategoryEntries = 256
)

// CategoryEntry tracks count, decayed weight, and first/last seen timestamps for one category key.
type CategoryEntry struct {
	Count         uint64  `json:"count"`
	DecayedWeight float64 `json:"decayed_weight"`
	FirstSeenMS   int64   `json:"first_seen_ms"`
	LastSeenMS    int64   `json:"last_seen_ms"`
}

// EffectiveWeight returns DecayedWeight when > 0, else float64(Count).
func (e *CategoryEntry) EffectiveWeight() float64 {
	if e.DecayedWeight > 0.0 {
		return e.DecayedWeight
	}
	return float64(e.Count)
}

// CategoryFreqState tracks bounded-cardinality categorical frequencies with O(1) lazy decay
// (strict (base * pendingScale) * elapsedFactor order, U-1), CE-15a decay vs undecayed eviction
// tiebreaks, SubkeyTTLSecs ghost-count cleanup (PRIM-07), and <= 256 entry cap.
type CategoryFreqState struct {
	TotalCount          uint64                    `json:"total_count"`
	DistinctSeen        uint64                    `json:"distinct_seen"`
	MaxEntries          int                       `json:"max_entries"`
	EvictedCount        uint64                    `json:"evicted_count"`
	ExpiredEvictedCount uint64                    `json:"expired_evicted_count"`
	SubkeyTTLSecs       *uint64                   `json:"subkey_ttl_secs"`
	DecayHalfLifeSecs   *float64                  `json:"decay_half_life_secs"`
	LastDecayTSMS       int64                     `json:"last_decay_ts_ms"`
	LastObservedTSMS    *int64                    `json:"last_observed_ts_ms,omitempty"`
	Entries             map[string]*CategoryEntry `json:"entries"`
	// Accumulated O(1) lazy decay multiplier (0.0 => 1.0) for large tables (len > 16).
	pendingDecayScale float64
}

type categoryFreqWire struct {
	TotalCount          uint64                    `json:"total_count"`
	DistinctSeen        uint64                    `json:"distinct_seen"`
	MaxEntries          int                       `json:"max_entries"`
	EvictedCount        uint64                    `json:"evicted_count"`
	ExpiredEvictedCount uint64                    `json:"expired_evicted_count"`
	SubkeyTTLSecs       *uint64                   `json:"subkey_ttl_secs"`
	DecayHalfLifeSecs   *float64                  `json:"decay_half_life_secs"`
	LastDecayTSMS       int64                     `json:"last_decay_ts_ms"`
	LastObservedTSMS    *int64                    `json:"last_observed_ts_ms,omitempty"`
	Entries             map[string]*CategoryEntry `json:"entries"`
}

// MarshalJSON materializes pendingDecayScale onto a temporary copy of Entries without mutating s (U-1).
func (s CategoryFreqState) MarshalJSON() ([]byte, error) {
	wire := categoryFreqWire{
		TotalCount:          s.TotalCount,
		DistinctSeen:        s.DistinctSeen,
		MaxEntries:          s.MaxEntries,
		EvictedCount:        s.EvictedCount,
		ExpiredEvictedCount: s.ExpiredEvictedCount,
		SubkeyTTLSecs:       s.SubkeyTTLSecs,
		DecayHalfLifeSecs:   s.DecayHalfLifeSecs,
		LastDecayTSMS:       s.LastDecayTSMS,
		LastObservedTSMS:    s.LastObservedTSMS,
		Entries:             s.Entries,
	}
	scale := s.activeDecayScale()
	if scale < 1.0 {
		entriesCopy := make(map[string]*CategoryEntry, len(s.Entries))
		for k, e := range s.Entries {
			if e == nil {
				continue
			}
			entriesCopy[k] = &CategoryEntry{
				Count:         e.Count,
				DecayedWeight: math.Max(e.EffectiveWeight()*scale, MinPositiveF64),
				FirstSeenMS:   e.FirstSeenMS,
				LastSeenMS:    e.LastSeenMS,
			}
		}
		wire.Entries = entriesCopy
	} else if wire.Entries == nil {
		wire.Entries = make(map[string]*CategoryEntry)
	}
	return json.Marshal(wire)
}

func validateCategoryCapacity(capVal int) error {
	if capVal <= 0 || capVal > MaxAllowedCategoryEntries {
		return fmt.Errorf("category_freq max_entries must be in 1..=%d", MaxAllowedCategoryEntries)
	}
	return nil
}

func validateCategorySubkeyTTL(ttl uint64) error {
	if ttl == 0 || ttl > MaxTTLSecs {
		return fmt.Errorf("category_freq subkey_ttl_secs must be in 1..=%d", MaxTTLSecs)
	}
	return nil
}

func validateCategoryHalfLife(hl float64) error {
	if !IsFinite(hl) || hl <= 0.0 || hl > float64(MaxTTLSecs) {
		return fmt.Errorf("category_freq decay_half_life_secs must be finite and in (0, %d]", MaxTTLSecs)
	}
	return nil
}

func categoryExpiredAt(lastSeenMS, referenceTSMS int64, ttlSecs uint64) bool {
	return SaturatingSubInt64(referenceTSMS, lastSeenMS) > SaturatingMulInt64(int64(ttlSecs), 1000)
}

func categoryDecayFactor(referenceTSMS, eventTSMS int64, halfLifeSecs float64) float64 {
	diff := SaturatingSubInt64(referenceTSMS, eventTSMS)
	if diff < 0 {
		diff = 0
	}
	elapsedSecs := float64(diff) / 1000.0
	return math.Exp(-elapsedSecs * math.Ln2 / halfLifeSecs)
}

func uint64PtrEqual(a, b *uint64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

// NewCategoryFreqState constructs a validated CategoryFreqState.
func NewCategoryFreqState(maxEntries int, subkeyTTLSecs *uint64, decayHalfLifeSecs *float64) (*CategoryFreqState, error) {
	if err := validateCategoryCapacity(maxEntries); err != nil {
		return nil, err
	}
	var ttlCopy *uint64
	if subkeyTTLSecs != nil {
		if err := validateCategorySubkeyTTL(*subkeyTTLSecs); err != nil {
			return nil, err
		}
		v := *subkeyTTLSecs
		ttlCopy = &v
	}
	var hlCopy *float64
	if decayHalfLifeSecs != nil {
		if err := validateCategoryHalfLife(*decayHalfLifeSecs); err != nil {
			return nil, err
		}
		v := *decayHalfLifeSecs
		hlCopy = &v
	}
	return &CategoryFreqState{
		MaxEntries:        maxEntries,
		SubkeyTTLSecs:     ttlCopy,
		DecayHalfLifeSecs: hlCopy,
		Entries:           make(map[string]*CategoryEntry),
	}, nil
}

func (s *CategoryFreqState) Type() PrimitiveType        { return PrimitiveCategoryFreq }
func (s *CategoryFreqState) SampleCount() uint64        { return s.TotalCount }
func (s *CategoryFreqState) MinScorableSamples() uint64 { return 1 }
func (s *CategoryFreqState) IsScorable(evalTSMS int64) bool {
	return s.EffectiveTotalAt(evalTSMS) >= 1
}

// jsonEscapedStrLen computes the exact serialized byte length of s when encoded by Go's encoding/json,
// accounting for 2-byte escapes (\", \\, \n, \r, \t) and 6-byte \uXXXX escapes (control chars, HTML-escaped chars, U+2028/U+2029).
func jsonEscapedStrLen(s string) int {
	n := 0
	for _, r := range s {
		switch r {
		case '"', '\\', '\n', '\r', '\t':
			n += 2
		case '<', '>', '&', '\u2028', '\u2029':
			n += 6
		default:
			if r < 0x20 {
				n += 6
			} else {
				n += utf8.RuneLen(r)
			}
		}
	}
	return n
}

func (s *CategoryFreqState) EstimatedBytes() int {
	total := 240
	for k := range s.Entries {
		total += jsonEscapedStrLen(k) + 96
	}
	return total
}

func (s *CategoryFreqState) Clone() FeatureState {
	if s == nil {
		return nil
	}
	cp := *s
	if s.SubkeyTTLSecs != nil {
		v := *s.SubkeyTTLSecs
		cp.SubkeyTTLSecs = &v
	}
	if s.DecayHalfLifeSecs != nil {
		v := *s.DecayHalfLifeSecs
		cp.DecayHalfLifeSecs = &v
	}
	if s.LastObservedTSMS != nil {
		v := *s.LastObservedTSMS
		cp.LastObservedTSMS = &v
	}
	cp.Entries = make(map[string]*CategoryEntry, len(s.Entries))
	for k, e := range s.Entries {
		if e != nil {
			ec := *e
			cp.Entries[k] = &ec
		}
	}
	return &cp
}

func (s *CategoryFreqState) Validate() error {
	if err := validateCategoryCapacity(s.MaxEntries); err != nil {
		return err
	}
	if len(s.Entries) > s.MaxEntries {
		return fmt.Errorf("category_freq entries exceeds max_entries")
	}
	if s.SubkeyTTLSecs != nil {
		if err := validateCategorySubkeyTTL(*s.SubkeyTTLSecs); err != nil {
			return err
		}
	}
	if s.DecayHalfLifeSecs != nil {
		if err := validateCategoryHalfLife(*s.DecayHalfLifeSecs); err != nil {
			return err
		}
	}
	var entrySumLo, entrySumHi uint64
	for k, e := range s.Entries {
		if len(k) == 0 || len(k) > 512 {
			return fmt.Errorf("category_freq key length must be in 1..=512")
		}
		if e == nil {
			return fmt.Errorf("category_freq contains nil entry for %q", k)
		}
		if !IsFinite(e.DecayedWeight) || e.DecayedWeight < 0.0 || e.DecayedWeight > MaxSafeAccum {
			return fmt.Errorf("category_freq decayed_weight must be finite and within safe bounds")
		}
		if s.LastObservedTSMS != nil && e.LastSeenMS > *s.LastObservedTSMS {
			return fmt.Errorf("category_freq last_observed_ts_ms precedes a retained category")
		}
		var carry uint64
		entrySumLo, carry = bits.Add64(entrySumLo, e.Count, 0)
		entrySumHi += carry
	}
	if entrySumHi > 0 || entrySumLo > s.TotalCount {
		return fmt.Errorf("category_freq sum of entry counts exceeds total_count")
	}
	return nil
}

func (s *CategoryFreqState) activeDecayScale() float64 {
	if s.pendingDecayScale > 0.0 && s.pendingDecayScale < 1.0 {
		return s.pendingDecayScale
	}
	return 1.0
}

func (s *CategoryFreqState) trueWeight(entry *CategoryEntry) float64 {
	base := entry.EffectiveWeight()
	scale := s.activeDecayScale()
	if scale < 1.0 {
		return math.Max(base*scale, MinPositiveF64)
	}
	return base
}

func (s *CategoryFreqState) materializePendingDecay() {
	scale := s.activeDecayScale()
	if scale < 1.0 {
		for _, entry := range s.Entries {
			base := entry.EffectiveWeight()
			entry.DecayedWeight = math.Max(base*scale, MinPositiveF64)
		}
		s.pendingDecayScale = 0.0
	}
}

func (s *CategoryFreqState) latestTSMS() (int64, bool) {
	if s.LastObservedTSMS != nil {
		return *s.LastObservedTSMS, true
	}
	var maxTS int64
	hasMax := false
	for _, e := range s.Entries {
		if !hasMax || e.LastSeenMS > maxTS {
			maxTS = e.LastSeenMS
			hasMax = true
		}
	}
	if s.LastDecayTSMS != 0 && (!hasMax || s.LastDecayTSMS > maxTS) {
		maxTS = s.LastDecayTSMS
		hasMax = true
	}
	return maxTS, hasMax
}

func (s *CategoryFreqState) decayReferenceTSMS() (int64, bool) {
	if s.LastDecayTSMS != 0 || (s.DecayHalfLifeSecs != nil && s.LastObservedTSMS != nil && *s.LastObservedTSMS == 0) {
		return s.LastDecayTSMS, true
	}
	var maxTS int64
	hasMax := false
	for _, e := range s.Entries {
		if !hasMax || e.LastSeenMS > maxTS {
			maxTS = e.LastSeenMS
			hasMax = true
		}
	}
	return maxTS, hasMax
}

// Observe incorporates a category key observation with optional config overrides.
func (s *CategoryFreqState) Observe(key string, count uint64, maxEntries *int, subkeyTTLSecs *uint64, decayHalfLifeSecs *float64, tsMS int64) error {
	if len(key) == 0 || len(key) > 256 {
		return fmt.Errorf("category key length must be in 1..=256")
	}
	if count == 0 {
		return fmt.Errorf("category count must be > 0")
	}
	if maxEntries != nil {
		if err := validateCategoryCapacity(*maxEntries); err != nil {
			return err
		}
	}
	if subkeyTTLSecs != nil {
		if err := validateCategorySubkeyTTL(*subkeyTTLSecs); err != nil {
			return err
		}
	}
	if decayHalfLifeSecs != nil {
		if err := validateCategoryHalfLife(*decayHalfLifeSecs); err != nil {
			return err
		}
	}
	if s.Entries == nil {
		s.Entries = make(map[string]*CategoryEntry)
	}
	effTTL := subkeyTTLSecs
	if effTTL == nil {
		effTTL = s.SubkeyTTLSecs
	}
	effHL := decayHalfLifeSecs
	if effHL == nil {
		effHL = s.DecayHalfLifeSecs
	}
	var decayBaseTS int64
	hasDecayBase := false
	if effHL != nil {
		decayBaseTS, hasDecayBase = s.decayReferenceTSMS()
	}
	refTS := tsMS
	if latest, ok := s.latestTSMS(); ok && latest > refTS {
		refTS = latest
	}

	// O(1) lazy-decay fast path for existing key in large tables (> 16 entries) without TTL/shrink.
	if effTTL == nil && maxEntries == nil && len(s.Entries) <= s.MaxEntries && effHL != nil {
		hl := *effHL
		nextTotal, ok := CheckedAddUint64(s.TotalCount, count)
		if !ok {
			return fmt.Errorf("category_freq total_count overflowed uint64")
		}
		if len(s.Entries) > 16 {
			baseTS := refTS
			if hasDecayBase {
				baseTS = decayBaseTS
			}
			factor := 1.0
			if refTS > baseTS {
				factor = categoryDecayFactor(refTS, baseTS, hl)
			}
			nextScale := s.activeDecayScale() * factor
			if nextScale > 1e-100 {
				incomingW := math.Max(float64(count)*categoryDecayFactor(refTS, tsMS, hl), MinPositiveF64)
				storedInc := incomingW / nextScale
				if IsFinite(storedInc) && storedInc <= 1e200 {
					if entry, exists := s.Entries[key]; exists && entry != nil {
						nextCount, ok := CheckedAddUint64(entry.Count, count)
						if !ok {
							return fmt.Errorf("category_freq entry count overflowed uint64")
						}
						baseW := entry.EffectiveWeight()
						nextW := baseW + storedInc
						trueNextW := nextW * nextScale
						if IsFinite(nextW) && nextW <= 1e200 && IsFinite(trueNextW) && trueNextW <= MaxSafeAccum {
							entry.Count = nextCount
							entry.DecayedWeight = nextW
							if tsMS < entry.FirstSeenMS {
								entry.FirstSeenMS = tsMS
							}
							if tsMS > entry.LastSeenMS {
								entry.LastSeenMS = tsMS
							}
							s.TotalCount = nextTotal
							rt := refTS
							s.LastObservedTSMS = &rt
							if refTS > baseTS {
								s.pendingDecayScale = nextScale
								s.LastDecayTSMS = refTS
							}
							if decayHalfLifeSecs != nil {
								hlCopy := hl
								s.DecayHalfLifeSecs = &hlCopy
							}
							return nil
						}
					}
				}
			}
		}
	}

	// Atomic pre-validation before any state mutation.
	_, keyPresent := s.Entries[key]
	isIncomingExpired := !keyPresent && effTTL != nil && categoryExpiredAt(tsMS, refTS, *effTTL)
	if !isIncomingExpired {
		var expiredCount uint64
		if effTTL != nil {
			for _, e := range s.Entries {
				if categoryExpiredAt(e.LastSeenMS, refTS, *effTTL) {
					expiredCount = SaturatingAddUint64(expiredCount, e.Count)
				}
			}
		}
		if _, ok := CheckedAddUint64(SaturatingSubUint64(s.TotalCount, expiredCount), count); !ok {
			return fmt.Errorf("category_freq total_count overflowed uint64")
		}
		if entry, ok := s.Entries[key]; ok && entry != nil {
			entryExpired := effTTL != nil && categoryExpiredAt(entry.LastSeenMS, refTS, *effTTL)
			if !entryExpired {
				if _, ok := CheckedAddUint64(entry.Count, count); !ok {
					return fmt.Errorf("category_freq entry count overflowed uint64")
				}
				baseW := s.trueWeight(entry)
				decayedExisting := baseW
				if effHL != nil && hasDecayBase && refTS > decayBaseTS {
					decayedExisting = math.Max(baseW*categoryDecayFactor(refTS, decayBaseTS, *effHL), MinPositiveF64)
				}
				incomingW := float64(count)
				if effHL != nil {
					incomingW = math.Max(float64(count)*categoryDecayFactor(refTS, tsMS, *effHL), MinPositiveF64)
				}
				nextW := decayedExisting + incomingW
				if !IsFinite(nextW) || nextW > MaxSafeAccum {
					return fmt.Errorf("category_freq decayed_weight overflowed safe finite range")
				}
			}
		}
	}

	if maxEntries != nil {
		s.MaxEntries = *maxEntries
	}
	if subkeyTTLSecs != nil {
		v := *subkeyTTLSecs
		s.SubkeyTTLSecs = &v
	}
	if decayHalfLifeSecs != nil {
		v := *decayHalfLifeSecs
		s.DecayHalfLifeSecs = &v
	}

	s.PruneExpiredSubkeys(refTS)
	if _, exists := s.Entries[key]; !exists && s.SubkeyTTLSecs != nil && categoryExpiredAt(tsMS, refTS, *s.SubkeyTTLSecs) {
		s.enforceCapacity()
		return nil
	}

	s.applyLazyDecay(refTS, decayBaseTS, hasDecayBase)
	incomingWeight := float64(count)
	if s.DecayHalfLifeSecs != nil {
		incomingWeight = math.Max(float64(count)*categoryDecayFactor(refTS, tsMS, *s.DecayHalfLifeSecs), MinPositiveF64)
	}

	nextTotal, ok := CheckedAddUint64(s.TotalCount, count)
	if !ok {
		return fmt.Errorf("category_freq total_count overflowed uint64")
	}

	scale := s.activeDecayScale()
	if scale < 1.0 {
		scaledIn := incomingWeight / scale
		needsMat := !IsFinite(scaledIn) || scaledIn > 1e200
		if !needsMat {
			if e, exists := s.Entries[key]; exists && e != nil {
				b := e.EffectiveWeight()
				if !IsFinite(b+scaledIn) || (b+scaledIn) > 1e200 {
					needsMat = true
				}
			}
		}
		if needsMat {
			s.materializePendingDecay()
			scale = 1.0
		}
	}
	storedIncoming := incomingWeight
	if scale < 1.0 {
		storedIncoming = incomingWeight / scale
	}

	var existingNextCount uint64
	var existingNextW float64
	hasExisting := false
	if entry, ok := s.Entries[key]; ok && entry != nil {
		nc, ok2 := CheckedAddUint64(entry.Count, count)
		if !ok2 {
			return fmt.Errorf("category_freq entry count overflowed uint64")
		}
		baseW := entry.EffectiveWeight()
		nextW := baseW + storedIncoming
		trueNextW := nextW
		if scale < 1.0 {
			trueNextW = nextW * scale
		}
		if !IsFinite(trueNextW) || trueNextW > MaxSafeAccum {
			return fmt.Errorf("category_freq decayed_weight overflowed safe finite range")
		}
		existingNextCount = nc
		existingNextW = nextW
		hasExisting = true
	}

	s.TotalCount = nextTotal
	if hasExisting {
		entry := s.Entries[key]
		entry.Count = existingNextCount
		entry.DecayedWeight = existingNextW
		if tsMS < entry.FirstSeenMS {
			entry.FirstSeenMS = tsMS
		}
		if tsMS > entry.LastSeenMS {
			entry.LastSeenMS = tsMS
		}
	} else {
		s.DistinctSeen = SaturatingAddUint64(s.DistinctSeen, 1)
		s.Entries[key] = &CategoryEntry{
			Count:         count,
			DecayedWeight: storedIncoming,
			FirstSeenMS:   tsMS,
			LastSeenMS:    tsMS,
		}
	}
	s.enforceCapacity()
	return nil
}

func (s *CategoryFreqState) applyLazyDecay(tsMS, baseTS int64, hasBase bool) {
	if s.DecayHalfLifeSecs == nil {
		return
	}
	hl := *s.DecayHalfLifeSecs
	if !IsFinite(hl) || hl <= 0.0 {
		return
	}
	if len(s.Entries) == 0 {
		s.LastDecayTSMS = tsMS
		return
	}
	if !hasBase {
		baseTS = tsMS
	}
	if tsMS > baseTS {
		factor := categoryDecayFactor(tsMS, baseTS, hl)
		scale := s.activeDecayScale()
		combined := scale * factor
		if len(s.Entries) > 16 && combined > 1e-100 {
			s.pendingDecayScale = combined
			s.LastDecayTSMS = tsMS
			return
		}
		for _, entry := range s.Entries {
			base := entry.EffectiveWeight()
			// U-1 strict evaluation order: (base * pendingScale) * elapsedFactor
			// so a large stored weight (~2^200) scaled by ~2^-200 survives a 1000-half-life jump!
			entry.DecayedWeight = math.Max((base*scale)*factor, MinPositiveF64)
		}
		s.pendingDecayScale = 0.0
		s.LastDecayTSMS = tsMS
	}
}

type evictionCandidate struct {
	key        string
	weight     float64
	count      uint64
	lastSeenMS int64
}

func compareEviction(a, b evictionCandidate, decayActive bool) int {
	if c := totalCmpF64(a.weight, b.weight); c != 0 {
		return c
	}
	// CE-15a: decayed entries tie-break by recency (last_seen_ms) BEFORE raw count;
	// undecayed entries tie-break by raw count BEFORE recency.
	if decayActive {
		if a.lastSeenMS != b.lastSeenMS {
			if a.lastSeenMS < b.lastSeenMS {
				return -1
			}
			return 1
		}
		if a.count != b.count {
			if a.count < b.count {
				return -1
			}
			return 1
		}
	} else {
		if a.count != b.count {
			if a.count < b.count {
				return -1
			}
			return 1
		}
		if a.lastSeenMS != b.lastSeenMS {
			if a.lastSeenMS < b.lastSeenMS {
				return -1
			}
			return 1
		}
	}
	if a.key < b.key {
		return -1
	}
	if a.key > b.key {
		return 1
	}
	return 0
}

func (s *CategoryFreqState) enforceCapacity() {
	if len(s.Entries) <= s.MaxEntries {
		return
	}
	excess := len(s.Entries) - s.MaxEntries
	decayActive := s.DecayHalfLifeSecs != nil
	if excess == 1 {
		var best evictionCandidate
		hasBest := false
		for k, e := range s.Entries {
			cand := evictionCandidate{
				key:        k,
				weight:     s.trueWeight(e),
				count:      e.Count,
				lastSeenMS: e.LastSeenMS,
			}
			if !hasBest || compareEviction(cand, best, decayActive) < 0 {
				best = cand
				hasBest = true
			}
		}
		if hasBest {
			delete(s.Entries, best.key)
			s.EvictedCount = SaturatingAddUint64(s.EvictedCount, 1)
		}
		return
	}
	ranked := make([]evictionCandidate, 0, len(s.Entries))
	for k, e := range s.Entries {
		ranked = append(ranked, evictionCandidate{
			key:        k,
			weight:     s.trueWeight(e),
			count:      e.Count,
			lastSeenMS: e.LastSeenMS,
		})
	}
	sort.Slice(ranked, func(i, j int) bool {
		return compareEviction(ranked[i], ranked[j], decayActive) < 0
	})
	for i := 0; i < excess && i < len(ranked); i++ {
		if _, ok := s.Entries[ranked[i].key]; ok {
			delete(s.Entries, ranked[i].key)
			s.EvictedCount = SaturatingAddUint64(s.EvictedCount, 1)
		}
	}
}

// PruneExpiredSubkeys removes TTL-expired entries relative to refTSMS and clears ghost total_count (PRIM-07).
func (s *CategoryFreqState) PruneExpiredSubkeys(refTSMS int64) {
	prevLatest, hasPrev := s.latestTSMS()
	referenceTS := refTSMS
	if hasPrev && prevLatest > referenceTS {
		referenceTS = prevLatest
	}
	rt := referenceTS
	s.LastObservedTSMS = &rt
	if s.SubkeyTTLSecs == nil {
		return
	}
	ttlSecs := *s.SubkeyTTLSecs
	var removedCount, removedKeys uint64
	for k, e := range s.Entries {
		if categoryExpiredAt(e.LastSeenMS, referenceTS, ttlSecs) {
			removedCount = SaturatingAddUint64(removedCount, e.Count)
			removedKeys++
			delete(s.Entries, k)
		}
	}
	if removedKeys > 0 {
		s.TotalCount = SaturatingSubUint64(s.TotalCount, removedCount)
		s.ExpiredEvictedCount = SaturatingAddUint64(s.ExpiredEvictedCount, removedKeys)
	}
	// PRIM-07 ghost-count fix: if even the latest observation has aged past TTL, total_count -> 0.
	if hasPrev && categoryExpiredAt(prevLatest, referenceTS, ttlSecs) {
		s.TotalCount = 0
	}
}

// EffectiveTotalAt returns the non-expired total observation count at evalTSMS (PRIM-07 ghost-count fix).
func (s *CategoryFreqState) EffectiveTotalAt(evalTSMS int64) uint64 {
	if s.SubkeyTTLSecs == nil {
		return s.TotalCount
	}
	ttlSecs := *s.SubkeyTTLSecs
	latest, hasLatest := s.latestTSMS()
	referenceTS := evalTSMS
	if hasLatest && latest > referenceTS {
		referenceTS = latest
	}
	if hasLatest && categoryExpiredAt(latest, referenceTS, ttlSecs) {
		return 0
	}
	var expiredCount uint64
	for _, e := range s.Entries {
		if categoryExpiredAt(e.LastSeenMS, referenceTS, ttlSecs) {
			expiredCount = SaturatingAddUint64(expiredCount, e.Count)
		}
	}
	return SaturatingSubUint64(s.TotalCount, expiredCount)
}

// Merge implements FeatureState.Merge.
func (s *CategoryFreqState) Merge(other FeatureState) error {
	if other == nil {
		return fmt.Errorf("%w: expected %s, got nil", ErrFeatureTypeMismatch, s.Type())
	}
	o, ok := other.(*CategoryFreqState)
	if !ok {
		return fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, s.Type(), other.Type())
	}
	if o == nil {
		return fmt.Errorf("%w: expected %s, got nil", ErrFeatureTypeMismatch, s.Type())
	}
	return s.MergeCategory(o)
}

// MergeCategory merges other into s with time-aligned decay, TTL pruning, and U-1 order preservation.
func (s *CategoryFreqState) MergeCategory(other *CategoryFreqState) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if other == nil {
		return nil
	}
	if err := other.Validate(); err != nil {
		return err
	}
	selfEmpty := s.TotalCount == 0 && len(s.Entries) == 0
	otherEmpty := other.TotalCount == 0 && len(other.Entries) == 0
	if !uint64PtrEqual(s.SubkeyTTLSecs, other.SubkeyTTLSecs) {
		allowAdopt := (selfEmpty && s.SubkeyTTLSecs == nil) || (otherEmpty && other.SubkeyTTLSecs == nil)
		if !allowAdopt {
			return fmt.Errorf("cannot merge category_freq states with different subkey_ttl_secs")
		}
	}
	if !floatPtrEqual(s.DecayHalfLifeSecs, other.DecayHalfLifeSecs) {
		allowAdopt := (selfEmpty && s.DecayHalfLifeSecs == nil) || (otherEmpty && other.DecayHalfLifeSecs == nil)
		if !allowAdopt {
			return fmt.Errorf("cannot merge category_freq states with different decay_half_life_secs")
		}
	}

	effTTL := s.SubkeyTTLSecs
	if effTTL == nil {
		effTTL = other.SubkeyTTLSecs
	}
	selfLatest, hasSelfLatest := s.latestTSMS()
	otherLatest, hasOtherLatest := other.latestTSMS()
	var refTS int64
	hasRefTS := false
	if hasSelfLatest {
		refTS = selfLatest
		hasRefTS = true
	}
	if hasOtherLatest && (!hasRefTS || otherLatest > refTS) {
		refTS = otherLatest
		hasRefTS = true
	}

	isExpired := func(e *CategoryEntry) bool {
		return hasRefTS && effTTL != nil && categoryExpiredAt(e.LastSeenMS, refTS, *effTTL)
	}
	selfAllExpired := hasRefTS && effTTL != nil && hasSelfLatest && categoryExpiredAt(selfLatest, refTS, *effTTL)
	otherAllExpired := hasRefTS && effTTL != nil && hasOtherLatest && categoryExpiredAt(otherLatest, refTS, *effTTL)

	var selfExpiredCount uint64
	if selfAllExpired {
		selfExpiredCount = s.TotalCount
	} else if effTTL != nil {
		for _, e := range s.Entries {
			if isExpired(e) {
				selfExpiredCount = SaturatingAddUint64(selfExpiredCount, e.Count)
			}
		}
	}

	decayHL := s.DecayHalfLifeSecs
	if decayHL == nil {
		decayHL = other.DecayHalfLifeSecs
	}
	var validHL float64
	hasValidHL := false
	if decayHL != nil && IsFinite(*decayHL) && *decayHL > 0.0 {
		validHL = *decayHL
		hasValidHL = true
	}
	selfBaseTS, hasSelfBase := s.decayReferenceTSMS()
	otherBaseTS, hasOtherBase := other.decayReferenceTSMS()
	selfFactor, otherFactor := 1.0, 1.0
	var targetDecayTS int64
	hasTargetDecayTS := false
	if hasValidHL && hasSelfBase && hasOtherBase {
		targetDecayTS = selfBaseTS
		if otherBaseTS > targetDecayTS {
			targetDecayTS = otherBaseTS
		}
		hasTargetDecayTS = true
		selfFactor = categoryDecayFactor(targetDecayTS, selfBaseTS, validHL)
		otherFactor = categoryDecayFactor(targetDecayTS, otherBaseTS, validHL)
	} else {
		if hasSelfBase {
			targetDecayTS = selfBaseTS
			hasTargetDecayTS = true
		}
		if hasOtherBase && (!hasTargetDecayTS || otherBaseTS > targetDecayTS) {
			targetDecayTS = otherBaseTS
			hasTargetDecayTS = true
		}
	}
	scaledWeight := func(base, factor float64) float64 {
		if factor < 1.0 {
			return math.Max(base*factor, MinPositiveF64)
		}
		return base
	}

	var otherSurvivingSum, otherExpiredCount, otherExpiredKeys uint64
	for k, oe := range other.Entries {
		if isExpired(oe) {
			otherExpiredCount = SaturatingAddUint64(otherExpiredCount, oe.Count)
			otherExpiredKeys++
			continue
		}
		if oe.Count == 0 {
			continue
		}
		var ok bool
		otherSurvivingSum, ok = CheckedAddUint64(otherSurvivingSum, oe.Count)
		if !ok {
			return fmt.Errorf("category_freq merge total_count overflowed uint64")
		}
		if entry, exists := s.Entries[k]; exists && entry != nil && !isExpired(entry) {
			if _, ok := CheckedAddUint64(entry.Count, oe.Count); !ok {
				return fmt.Errorf("category_freq merge entry count overflowed uint64")
			}
			// trueWeight applies pendingScale first, then scaledWeight applies elapsed factor (U-1).
			mergedW := scaledWeight(s.trueWeight(entry), selfFactor) + scaledWeight(other.trueWeight(oe), otherFactor)
			if !IsFinite(mergedW) || mergedW > MaxSafeAccum {
				return fmt.Errorf("category_freq merge decayed_weight overflowed safe finite range")
			}
		}
	}
	var otherEffectiveTotal uint64
	if !otherAllExpired {
		otherEffectiveTotal = SaturatingSubUint64(other.TotalCount, otherExpiredCount)
		if otherSurvivingSum > otherEffectiveTotal {
			otherEffectiveTotal = otherSurvivingSum
		}
	}
	nextTotalCount, ok := CheckedAddUint64(SaturatingSubUint64(s.TotalCount, selfExpiredCount), otherEffectiveTotal)
	if !ok {
		return fmt.Errorf("category_freq merge total_count overflowed uint64")
	}

	selfWasEmpty := len(s.Entries) == 0 && s.TotalCount == 0 && s.DistinctSeen == 0
	s.materializePendingDecay()
	if s.Entries == nil {
		s.Entries = make(map[string]*CategoryEntry)
	}
	if effTTL != nil {
		v := *effTTL
		s.SubkeyTTLSecs = &v
	}
	if hasRefTS {
		s.PruneExpiredSubkeys(refTS)
	}
	if s.DecayHalfLifeSecs == nil && other.DecayHalfLifeSecs != nil {
		v := *other.DecayHalfLifeSecs
		s.DecayHalfLifeSecs = &v
	}
	if selfFactor < 1.0 {
		for _, entry := range s.Entries {
			entry.DecayedWeight = scaledWeight(entry.EffectiveWeight(), selfFactor)
		}
	}
	for k, oe := range other.Entries {
		if oe == nil || oe.Count == 0 || isExpired(oe) {
			continue
		}
		oeW := scaledWeight(other.trueWeight(oe), otherFactor)
		if entry, exists := s.Entries[k]; exists && entry != nil {
			oldWeight := entry.EffectiveWeight()
			entry.Count += oe.Count
			entry.DecayedWeight = oldWeight + oeW
			if oe.FirstSeenMS < entry.FirstSeenMS {
				entry.FirstSeenMS = oe.FirstSeenMS
			}
			if oe.LastSeenMS > entry.LastSeenMS {
				entry.LastSeenMS = oe.LastSeenMS
			}
		} else {
			if !selfWasEmpty {
				s.DistinctSeen = SaturatingAddUint64(s.DistinctSeen, 1)
			}
			cloned := *oe
			if otherFactor < 1.0 || other.activeDecayScale() < 1.0 {
				cloned.DecayedWeight = oeW
			}
			s.Entries[k] = &cloned
		}
	}
	if selfWasEmpty {
		s.DistinctSeen = other.DistinctSeen
		if uint64(len(s.Entries)) > s.DistinctSeen {
			s.DistinctSeen = uint64(len(s.Entries))
		}
	} else if other.DistinctSeen > s.DistinctSeen {
		s.DistinctSeen = other.DistinctSeen
	}
	s.TotalCount = nextTotalCount
	s.EvictedCount = SaturatingAddUint64(s.EvictedCount, other.EvictedCount)
	s.ExpiredEvictedCount = SaturatingAddUint64(SaturatingAddUint64(s.ExpiredEvictedCount, other.ExpiredEvictedCount), otherExpiredKeys)
	s.enforceCapacity()
	if hasTargetDecayTS {
		s.LastDecayTSMS = targetDecayTS
	} else if other.LastDecayTSMS > s.LastDecayTSMS {
		s.LastDecayTSMS = other.LastDecayTSMS
	}
	return nil
}

// Probabilities returns the normalized probability distribution over retained entries (for JSD/PSI drift).
// Sums in deterministic ascending key order (matching ModelKV Rust BTreeMap) and accumulates
// undecayed counts in 128-bit integer arithmetic before converting to float64.
func (s *CategoryFreqState) Probabilities() map[string]float64 {
	out := make(map[string]float64, len(s.Entries))
	keys := make([]string, 0, len(s.Entries))
	for k := range s.Entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	if s.DecayHalfLifeSecs != nil {
		var sumW float64
		for _, k := range keys {
			if e := s.Entries[k]; e != nil {
				sumW += s.trueWeight(e)
			}
		}
		if sumW > 0.0 && IsFinite(sumW) {
			for _, k := range keys {
				if e := s.Entries[k]; e != nil {
					out[k] = ClampF64(s.trueWeight(e)/sumW, 0.0, 1.0)
				}
			}
			return out
		}
	}
	var sumLo, sumHi uint64
	for _, k := range keys {
		if e := s.Entries[k]; e != nil {
			var carry uint64
			sumLo, carry = bits.Add64(sumLo, e.Count, 0)
			sumHi += carry
		}
	}
	if sumLo == 0 && sumHi == 0 {
		return out
	}
	denom := float64(sumLo) + float64(sumHi)*math.Exp2(64)
	for _, k := range keys {
		if e := s.Entries[k]; e != nil {
			out[k] = float64(e.Count) / denom
		}
	}
	return out
}

// Evaluate implements FeatureState.Evaluate.
func (s *CategoryFreqState) Evaluate(feature string, obs Observation, evalTSMS int64, minSamples *uint64, _ ScoreDirection) (*FeatureEval, error) {
	if obs.Kind != ObsCategory {
		return nil, fmt.Errorf("%w: category_freq expects category observation, got %s", ErrFeatureTypeMismatch, obs.Kind)
	}
	return s.EvaluateKey(feature, obs.Category, evalTSMS, minSamples), nil
}

// EvaluateKey scores a category key against the frequency baseline at evalTSMS.
func (s *CategoryFreqState) EvaluateKey(feature, key string, evalTSMS int64, minSamples *uint64) *FeatureEval {
	referenceTS := evalTSMS
	allExpired := false
	if s.SubkeyTTLSecs != nil {
		latest, hasLatest := s.latestTSMS()
		if hasLatest && latest > referenceTS {
			referenceTS = latest
		}
		allExpired = hasLatest && categoryExpiredAt(latest, referenceTS, *s.SubkeyTTLSecs)
	}

	var expiredCount uint64
	var activeWeightSum float64
	if !allExpired && (s.SubkeyTTLSecs != nil || s.DecayHalfLifeSecs != nil) {
		keys := make([]string, 0, len(s.Entries))
		for k := range s.Entries {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			entry := s.Entries[k]
			if entry == nil {
				continue
			}
			if s.SubkeyTTLSecs != nil && categoryExpiredAt(entry.LastSeenMS, referenceTS, *s.SubkeyTTLSecs) {
				expiredCount = SaturatingAddUint64(expiredCount, entry.Count)
			} else if s.DecayHalfLifeSecs != nil {
				activeWeightSum += s.trueWeight(entry)
			}
		}
	}
	var effTotal uint64
	if !allExpired {
		effTotal = SaturatingSubUint64(s.TotalCount, expiredCount)
	}
	mat := MaturityFromSamples(effTotal, minSamples)

	var activeEntry *CategoryEntry
	if !allExpired {
		if entry, ok := s.Entries[key]; ok && entry != nil {
			if s.SubkeyTTLSecs == nil || !categoryExpiredAt(entry.LastSeenMS, referenceTS, *s.SubkeyTTLSecs) {
				activeEntry = entry
			}
		}
	}

	evalDecayFactor := 1.0
	if s.DecayHalfLifeSecs != nil && IsFinite(*s.DecayHalfLifeSecs) && *s.DecayHalfLifeSecs > 0.0 {
		if baseTS, ok := s.decayReferenceTSMS(); ok && evalTSMS > baseTS {
			evalDecayFactor = categoryDecayFactor(evalTSMS, baseTS, *s.DecayHalfLifeSecs)
		}
	}

	var reasons []string
	status := "ok"
	if mat == MaturityCold {
		status = "cold"
	}
	if activeEntry != nil {
		entryW := s.trueWeight(activeEntry)
		liveWeight := entryW * evalDecayFactor
		probability := 0.0
		if s.DecayHalfLifeSecs != nil && activeWeightSum > 0.0 {
			probability = ClampF64(entryW/activeWeightSum, 0.0, 1.0)
		} else if effTotal > 0 {
			probability = math.Min(float64(activeEntry.Count)/float64(effTotal), 1.0)
		}
		rarityScore := -math.Log10(math.Max(probability, 1e-9))
		ageMS := SaturatingSubInt64(evalTSMS, activeEntry.FirstSeenMS)
		if ageMS < 0 {
			ageMS = 0
		}

		var anomalyScore float64
		if effTotal >= 10 && probability < 0.01 {
			anomalyScore = 0.72
		} else if effTotal >= 10 && probability < 0.05 {
			anomalyScore = 0.45
		} else if effTotal >= 5 && probability < 0.10 {
			anomalyScore = 0.22
		} else {
			anomalyScore = 0.05 * (1.0 - probability)
		}

		if probability < 0.05 && effTotal >= 10 {
			reasons = append(reasons, fmt.Sprintf("rare_category (key='%s', share=%.2f%%)", key, probability*100.0))
		}
		if ageMS < 3_600_000 && activeEntry.Count <= 2 && effTotal >= 10 {
			anomalyScore = math.Max(anomalyScore, 0.55)
			reasons = append(reasons, fmt.Sprintf("recently_first_seen (age_secs=%d)", ageMS/1000))
		}
		anomalyScore = ClampF64(anomalyScore, 0.0, 1.0)
		return &FeatureEval{
			Feature:          feature,
			PrimitiveType:    PrimitiveCategoryFreq,
			Status:           status,
			Maturity:         mat,
			EffectiveSamples: effTotal,
			Score:            anomalyScore,
			Severity:         SeverityFromScore(anomalyScore),
			Reasons:          reasons,
			Unscorable:       effTotal < 1,
			InGate:           true,
			Metrics: map[string]any{
				"observed":       key,
				"is_first_seen":  false,
				"count":          activeEntry.Count,
				"decayed_weight": liveWeight,
				"total_count":    effTotal,
				"probability":    probability,
				"rarity_score":   rarityScore,
				"first_seen_ms":  activeEntry.FirstSeenMS,
				"last_seen_ms":   activeEntry.LastSeenMS,
				"age_ms":         ageMS,
				"distinct_seen":  s.DistinctSeen,
			},
		}
	}

	maturityBoost := ClampF64(math.Log1p(float64(effTotal))/4.0, 0.0, 0.35)
	anomalyScore := 0.45
	if effTotal >= 5 {
		anomalyScore = math.Min(0.65+maturityBoost, 0.95)
	}
	rarityScore := math.Log10(float64(effTotal)+1.0) + 1.0
	reasons = append(reasons, fmt.Sprintf("first_seen_category (key='%s', prior_observations=%d)", key, effTotal))
	return &FeatureEval{
		Feature:          feature,
		PrimitiveType:    PrimitiveCategoryFreq,
		Status:           status,
		Maturity:         mat,
		EffectiveSamples: effTotal,
		Score:            anomalyScore,
		Severity:         SeverityFromScore(anomalyScore),
		Reasons:          reasons,
		Unscorable:       effTotal < 1,
		InGate:           true,
		Metrics: map[string]any{
			"observed":      key,
			"is_first_seen": true,
			"count":         uint64(0),
			"total_count":   effTotal,
			"probability":   0.0,
			"rarity_score":  rarityScore,
			"distinct_seen": s.DistinctSeen,
		},
	}
}
