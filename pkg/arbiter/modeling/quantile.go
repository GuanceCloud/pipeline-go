package modeling

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"sort"
)

const (
	DefaultMaxCentroids = 64
	MinAllowedCentroids = 8
	MaxAllowedCentroids = 512
)

// Centroid represents a weighted cluster inside a T-Digest QuantileState.
type Centroid struct {
	Mean   float64 `json:"mean"`
	Weight float64 `json:"weight"`
}

func (c Centroid) isValid() bool {
	return IsFinite(c.Mean) && math.Abs(c.Mean) <= MaxSafeFinite &&
		IsFinite(c.Weight) && c.Weight > 0.0 && c.Weight <= MaxSafeFinite
}

// QuantileState implements a Merging T-Digest with arcsin k-scale compression for sharp tail
// quantile fidelity (P95/P99), compensated interpolation (CE-13a), safe bound clamping (CE-13/CE-18),
// unit-scale-invariant overshoot scoring (CE-8), and repeated-bound CDF/quantile preservation.
type QuantileState struct {
	Count        uint64     `json:"count"`
	Min          float64    `json:"min"`
	Max          float64    `json:"max"`
	MaxCentroids int        `json:"max_centroids"`
	P50          float64    `json:"p50"`
	P90          float64    `json:"p90"`
	P95          float64    `json:"p95"`
	P99          float64    `json:"p99"`
	Centroids    []Centroid `json:"centroids"`
}

type quantileWire struct {
	Count        uint64     `json:"count"`
	Min          float64    `json:"min"`
	Max          float64    `json:"max"`
	MaxCentroids int        `json:"max_centroids"`
	P50          float64    `json:"p50"`
	P90          float64    `json:"p90"`
	P95          float64    `json:"p95"`
	P99          float64    `json:"p99"`
	Centroids    []Centroid `json:"centroids"`
}

// MarshalJSON guarantees Centroids serializes as [] instead of null when empty.
func (s QuantileState) MarshalJSON() ([]byte, error) {
	wire := quantileWire(s)
	if wire.Centroids == nil {
		wire.Centroids = []Centroid{}
	}
	return json.Marshal(wire)
}

// UnmarshalJSON decodes a QuantileState JSON object with a non-nil Centroids slice.
func (s *QuantileState) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("quantile JSON must be an object")
	}
	var wire quantileWire
	if err := json.Unmarshal(trimmed, &wire); err != nil {
		return err
	}
	if wire.Centroids == nil {
		wire.Centroids = []Centroid{}
	}
	*s = QuantileState(wire)
	return nil
}

func validateMaxCentroids(maxCentroids int) error {
	if maxCentroids < MinAllowedCentroids || maxCentroids > MaxAllowedCentroids {
		return fmt.Errorf("max_centroids must be in %d..=%d", MinAllowedCentroids, MaxAllowedCentroids)
	}
	return nil
}

func clampCentroidsCap(v int) int {
	if v < MinAllowedCentroids {
		return MinAllowedCentroids
	}
	if v > MaxAllowedCentroids {
		return MaxAllowedCentroids
	}
	return v
}

// NewQuantileState constructs a validated empty QuantileState with maxCentroids in 8..=512.
func NewQuantileState(maxCentroids int) (*QuantileState, error) {
	if err := validateMaxCentroids(maxCentroids); err != nil {
		return nil, err
	}
	return &QuantileState{
		MaxCentroids: maxCentroids,
		Centroids:    []Centroid{},
	}, nil
}

func (s *QuantileState) Type() PrimitiveType        { return PrimitiveQuantile }
func (s *QuantileState) SampleCount() uint64        { return s.Count }
func (s *QuantileState) MinScorableSamples() uint64 { return 5 }
func (s *QuantileState) IsScorable(_ int64) bool    { return s.Count >= 5 }
func (s *QuantileState) EstimatedBytes() int        { return 256 + len(s.Centroids)*72 }

func (s *QuantileState) Clone() FeatureState {
	if s == nil {
		return nil
	}
	cp := *s
	if s.Centroids != nil {
		cp.Centroids = append([]Centroid(nil), s.Centroids...)
	} else {
		cp.Centroids = []Centroid{}
	}
	return &cp
}

// Validate checks structural, ordering, bound, and finite invariants on QuantileState.
func (s *QuantileState) Validate() error {
	if err := validateMaxCentroids(s.MaxCentroids); err != nil {
		return fmt.Errorf("quantile %w", err)
	}
	if s.Count == 0 && len(s.Centroids) > 0 {
		return fmt.Errorf("quantile centroids must be empty when count == 0")
	}
	if s.Count > 0 && len(s.Centroids) == 0 {
		return fmt.Errorf("quantile centroids must be non-empty when count > 0")
	}
	if len(s.Centroids) > s.MaxCentroids*4 {
		return fmt.Errorf("quantile centroids length exceeds allowed bound")
	}

	const maxCentroidWeight = float64(math.MaxUint64)
	totalWeight := 0.0
	prevMean := math.Inf(-1)
	for _, c := range s.Centroids {
		if err := ValidateSafeF64("quantile.centroid.mean", c.Mean); err != nil {
			return err
		}
		if c.Mean < prevMean {
			return fmt.Errorf("quantile centroids must be sorted by non-decreasing mean")
		}
		prevMean = c.Mean
		if !IsFinite(c.Weight) || c.Weight <= 0.0 || c.Weight > maxCentroidWeight {
			return fmt.Errorf("quantile centroid weight must be finite and in (0, uint64::MAX]")
		}
		totalWeight += c.Weight
	}
	if !IsFinite(totalWeight) || totalWeight > maxCentroidWeight*1.0001 {
		return fmt.Errorf("quantile total centroid weight exceeds safe uint64 bound")
	}

	for _, kv := range []struct {
		lbl string
		v   float64
	}{
		{"min", s.Min},
		{"max", s.Max},
		{"p50", s.P50},
		{"p90", s.P90},
		{"p95", s.P95},
		{"p99", s.P99},
	} {
		if err := ValidateSafeF64(kv.lbl, kv.v); err != nil {
			return err
		}
	}

	if s.Count > 0 {
		if s.Min > s.Max {
			return fmt.Errorf("quantile min must be <= max")
		}
		tol := 1e-6 * math.Max(math.Max(math.Abs(s.Min), math.Abs(s.Max)), 1.0)
		first := s.Centroids[0]
		last := s.Centroids[len(s.Centroids)-1]
		if first.Mean < s.Min-tol || last.Mean > s.Max+tol {
			return fmt.Errorf("quantile centroid means must lie within [min, max]")
		}
		if s.P50 < s.Min-tol ||
			s.P90 < s.P50-tol ||
			s.P95 < s.P90-tol ||
			s.P99 < s.P95-tol ||
			s.P99 > s.Max+tol {
			return fmt.Errorf("quantile cached percentiles must satisfy min <= p50 <= p90 <= p95 <= p99 <= max")
		}
	}
	return nil
}

// SetMaxCentroids updates MaxCentroids and compresses immediately if existing centroids exceed it.
func (s *QuantileState) SetMaxCentroids(maxCentroids int) error {
	if err := validateMaxCentroids(maxCentroids); err != nil {
		return err
	}
	if s.MaxCentroids == maxCentroids {
		return nil
	}
	s.MaxCentroids = maxCentroids
	if len(s.Centroids) > maxCentroids {
		s.Compress()
		s.RefreshCachedQuantiles()
	}
	return nil
}

// Observe ingests a single finite value into the T-Digest in sorted order.
func (s *QuantileState) Observe(value float64) error {
	if err := ValidateSafeF64("quantile value", value); err != nil {
		return err
	}
	s.RestoreCountWeights()
	if s.Count == 0 {
		s.Min = value
		s.Max = value
	} else {
		if value < s.Min {
			s.Min = value
		}
		if value > s.Max {
			s.Max = value
		}
	}
	s.Count = SaturatingAddUint64(s.Count, 1)
	// Binary search matching Rust slice::partition_point(|c| c.mean < value).
	pos := sort.Search(len(s.Centroids), func(i int) bool {
		return s.Centroids[i].Mean >= value
	})
	if pos < len(s.Centroids) && s.Centroids[pos].Mean == value {
		s.Centroids[pos].Weight += 1.0
	} else {
		s.Centroids = append(s.Centroids, Centroid{})
		copy(s.Centroids[pos+1:], s.Centroids[pos:])
		s.Centroids[pos] = Centroid{Mean: value, Weight: 1.0}
		capLimit := clampCentroidsCap(s.MaxCentroids)
		if len(s.Centroids) > capLimit*2 {
			s.Compress()
		}
	}
	s.RefreshCachedQuantiles()
	return nil
}

// ObserveBatch atomically validates and ingests up to MaxBatchObservations values in bounded chunks.
func (s *QuantileState) ObserveBatch(values []float64) error {
	if len(values) == 0 {
		return nil
	}
	if len(values) > MaxBatchObservations {
		return fmt.Errorf("observe_quantile_batch supports at most %d values per op", MaxBatchObservations)
	}
	for _, v := range values {
		if err := ValidateSafeF64("quantile batch value", v); err != nil {
			return err
		}
	}
	s.RestoreCountWeights()
	capLimit := clampCentroidsCap(s.MaxCentroids)
	chunkLimit := capLimit * 2
	if chunkLimit < 256 {
		chunkLimit = 256
	}
	for start := 0; start < len(values); start += chunkLimit {
		end := start + chunkLimit
		if end > len(values) {
			end = len(values)
		}
		for _, v := range values[start:end] {
			if s.Count == 0 {
				s.Min = v
				s.Max = v
			} else {
				if v < s.Min {
					s.Min = v
				}
				if v > s.Max {
					s.Max = v
				}
			}
			s.Count = SaturatingAddUint64(s.Count, 1)
			s.Centroids = append(s.Centroids, Centroid{Mean: v, Weight: 1.0})
		}
		if len(s.Centroids) > capLimit {
			s.Compress()
		} else {
			s.sortCentroids()
		}
	}
	s.RefreshCachedQuantiles()
	return nil
}

// MergeBuffered merges other's centroids by observation count without refreshing cached quantiles.
// Call FinalizeMerge once after a batch of buffered merges.
func (s *QuantileState) MergeBuffered(other *QuantileState) {
	if other == nil || other.Count == 0 {
		return
	}
	if s.Count > 1_000_000_000_000_000 {
		s.RestoreCountWeights()
	}
	if s.Count == 0 {
		s.Min = other.Min
		s.Max = other.Max
	} else {
		if other.Min < s.Min {
			s.Min = other.Min
		}
		if other.Max > s.Max {
			s.Max = other.Max
		}
	}
	s.Count = SaturatingAddUint64(s.Count, other.Count)

	total := 0.0
	for _, c := range other.Centroids {
		if c.isValid() {
			total += c.Weight
		}
	}
	count := float64(other.Count)
	for _, c := range other.Centroids {
		if c.isValid() {
			s.Centroids = append(s.Centroids, Centroid{
				Mean:   c.Mean,
				Weight: quantileCountWeight(c.Weight, total, count),
			})
		}
	}
	thresh := clampCentroidsCap(s.MaxCentroids) * 4
	if len(s.Centroids) > thresh {
		s.Compress()
	}
}

// FinalizeMerge compresses centroids and refreshes cached p50/p90/p95/p99 percentiles.
func (s *QuantileState) FinalizeMerge() {
	s.Compress()
	s.RefreshCachedQuantiles()
}

// Merge implements FeatureState.Merge.
func (s *QuantileState) Merge(other FeatureState) error {
	if other == nil {
		return fmt.Errorf("%w: expected %s, got nil", ErrFeatureTypeMismatch, s.Type())
	}
	o, ok := other.(*QuantileState)
	if !ok {
		return fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, s.Type(), other.Type())
	}
	if o == nil {
		return fmt.Errorf("%w: expected %s, got nil", ErrFeatureTypeMismatch, s.Type())
	}
	return s.MergeQuantile(o)
}

// MergeQuantile validates and merges another QuantileState by observation count.
func (s *QuantileState) MergeQuantile(other *QuantileState) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if other == nil {
		return nil
	}
	if err := other.Validate(); err != nil {
		return err
	}
	if other.Count == 0 {
		return nil
	}
	s.RestoreCountWeights()
	s.MergeBuffered(other)
	s.FinalizeMerge()
	return nil
}

func (s *QuantileState) sortCentroids() {
	sort.Slice(s.Centroids, func(i, j int) bool {
		return totalCmpF64(s.Centroids[i].Mean, s.Centroids[j].Mean) < 0
	})
}

// Compress runs Merging T-Digest compression using arcsin k-scale so tail quantiles keep fine resolution.
func (s *QuantileState) Compress() {
	kept := s.Centroids[:0]
	for _, c := range s.Centroids {
		if c.isValid() {
			kept = append(kept, c)
		}
	}
	s.Centroids = kept
	s.RestoreCountWeights()
	if len(s.Centroids) <= 1 {
		return
	}
	s.sortCentroids()

	totalWeight := 0.0
	for _, c := range s.Centroids {
		totalWeight += c.Weight
	}
	if !IsFinite(totalWeight) || totalWeight <= 0.0 {
		return
	}

	safeCap := clampCentroidsCap(s.MaxCentroids)
	s.MaxCentroids = safeCap
	compression := float64(safeCap)
	merged := make([]Centroid, 0, safeCap+2)
	cur := s.Centroids[0]
	weightSoFar := 0.0
	kStart := quantileKScale(0.0, compression)

	for i := 1; i < len(s.Centroids); i++ {
		next := s.Centroids[i]
		proposedWeight := cur.Weight + next.Weight
		qNext := ClampF64((weightSoFar+proposedWeight)/totalWeight, 0.0, 1.0)
		kNext := quantileKScale(qNext, compression)
		sameValue := cur.Mean == next.Mean

		if proposedWeight > 0.0 &&
			IsFinite(proposedWeight) &&
			proposedWeight <= MaxSafeFinite &&
			(sameValue || (kNext-kStart <= 1.0)) {
			// CE-13 & CE-18: clamp merged centroid mean safely within [min, max] without panicking on tolerance states.
			lo := math.Max(math.Min(cur.Mean, next.Mean), s.Min)
			hi := math.Min(math.Max(cur.Mean, next.Mean), s.Max)
			if lo > hi {
				lo = math.Min(s.Min, s.Max)
				hi = math.Max(s.Min, s.Max)
			}
			mean, _, _ := CombineMeans(cur.Mean, 0.0, cur.Weight, next.Mean, 0.0, next.Weight)
			cur.Mean = ClampF64(mean, lo, hi)
			cur.Weight = proposedWeight
		} else {
			weightSoFar += cur.Weight
			merged = append(merged, cur)
			kStart = quantileKScale(ClampF64(weightSoFar/totalWeight, 0.0, 1.0), compression)
			cur = next
		}
	}
	merged = append(merged, cur)
	s.Centroids = merged
}

// RestoreCountWeights rescales centroid weights so their sum matches float64(s.Count).
func (s *QuantileState) RestoreCountWeights() {
	count := float64(s.Count)
	total := 0.0
	for _, c := range s.Centroids {
		total += c.Weight
	}
	if count > 0.0 && IsFinite(total) && total > 0.0 && total != count {
		for i := range s.Centroids {
			s.Centroids[i].Weight = quantileCountWeight(s.Centroids[i].Weight, total, count)
		}
	}
}

// RefreshCachedQuantiles computes p50, p90, p95, p99 in a single fused centroid sweep.
func (s *QuantileState) RefreshCachedQuantiles() {
	if s.Count == 0 || len(s.Centroids) == 0 {
		s.P50 = 0.0
		s.P90 = 0.0
		s.P95 = 0.0
		s.P99 = 0.0
		return
	}
	total := 0.0
	for _, c := range s.Centroids {
		total += c.Weight
	}
	if !IsFinite(total) || total <= 0.0 {
		s.P50 = 0.0
		s.P90 = 0.0
		s.P95 = 0.0
		s.P99 = 0.0
		return
	}
	lowerWeight, upperWeight := s.boundWeights()
	qs := [4]float64{0.50, 0.90, 0.95, 0.99}
	var out [4]float64
	s.computeQuantilesWithWeights(qs[:], out[:], total, lowerWeight, upperWeight)
	s.P50 = out[0]
	s.P90 = out[1]
	s.P95 = out[2]
	s.P99 = out[3]
}

func (s *QuantileState) computeQuantilesWithWeights(qs, results []float64, total, lowerWeight, upperWeight float64) {
	n := len(qs)
	if len(s.Centroids) == 1 {
		for i := 0; i < n; i++ {
			results[i] = s.Centroids[0].Mean
		}
		return
	}
	var resolvedBuf [8]bool
	var resolved []bool
	if n <= len(resolvedBuf) {
		resolved = resolvedBuf[:n]
	} else {
		resolved = make([]bool, n)
	}
	first := s.Centroids[0]
	firstHalf := first.Weight / 2.0

	anyUnresolved := false
	for slot, q := range qs {
		results[slot] = s.Max
		// Explicit float64(...) disables ARM64 FMA contraction on (q*total) - cumulative / total - (q*total).
		index := float64(q * total)
		if lowerWeight > 1.0 && index < lowerWeight {
			results[slot] = s.Min
			resolved[slot] = true
		} else if upperWeight > 1.0 && total-index < upperWeight {
			results[slot] = s.Max
			resolved[slot] = true
		} else if index < firstHalf {
			frac := 0.0
			if first.Weight > 0.0 {
				frac = index / firstHalf
			}
			results[slot] = quantileInterpolate(s.Min, first.Mean, frac)
			resolved[slot] = true
		} else {
			anyUnresolved = true
		}
	}

	if !anyUnresolved {
		return
	}

	cumulative := firstHalf
	nextSlot := 0
	for nextSlot < n && resolved[nextSlot] {
		nextSlot++
	}
	for i := 0; i+1 < len(s.Centroids); i++ {
		if nextSlot >= n {
			break
		}
		left := s.Centroids[i]
		right := s.Centroids[i+1]
		delta := (left.Weight + right.Weight) / 2.0
		nextCum := cumulative + delta
		for nextSlot < n {
			if resolved[nextSlot] {
				nextSlot++
				continue
			}
			index := float64(qs[nextSlot] * total)
			if nextCum >= index {
				frac := 0.5
				if delta > 0.0 {
					frac = (index - cumulative) / delta
				}
				results[nextSlot] = quantileInterpolate(left.Mean, right.Mean, frac)
				resolved[nextSlot] = true
				nextSlot++
			} else {
				break
			}
		}
		cumulative = nextCum
	}
	last := s.Centroids[len(s.Centroids)-1]
	remaining := total - cumulative
	for slot := nextSlot; slot < n; slot++ {
		if !resolved[slot] {
			index := float64(qs[slot] * total)
			frac := 1.0
			if remaining > 0.0 {
				frac = ClampF64((index-cumulative)/remaining, 0.0, 1.0)
			}
			results[slot] = quantileInterpolate(last.Mean, s.Max, frac)
		}
	}
}

// Quantile estimates the value at rank q in [0.0, 1.0].
func (s *QuantileState) Quantile(q float64) float64 {
	if s.Count == 0 || len(s.Centroids) == 0 {
		return 0.0
	}
	total := 0.0
	for _, c := range s.Centroids {
		total += c.Weight
	}
	if !IsFinite(total) || total <= 0.0 {
		return 0.0
	}
	return s.quantileWithTotal(q, total)
}

func (s *QuantileState) quantileWithTotal(q, total float64) float64 {
	if s.Count == 0 || len(s.Centroids) == 0 || total <= 0.0 {
		return 0.0
	}
	q = ClampF64(q, 0.0, 1.0)
	if q == 0.0 {
		return s.Min
	}
	if q == 1.0 {
		return s.Max
	}
	if len(s.Centroids) == 1 {
		return s.Centroids[0].Mean
	}
	// Explicit float64(...) disables ARM64 FMA contraction on (q*total) - cumulative / total - (q*total).
	index := float64(q * total)

	// Centroids at either observed bound represent repeated values at that bound.
	lowerWeight, upperWeight := s.boundWeights()
	if lowerWeight > 1.0 && index < lowerWeight {
		return s.Min
	}
	if upperWeight > 1.0 && total-index < upperWeight {
		return s.Max
	}

	first := s.Centroids[0]
	if index < first.Weight/2.0 {
		frac := 0.0
		if first.Weight > 0.0 {
			frac = index / (first.Weight / 2.0)
		}
		return quantileInterpolate(s.Min, first.Mean, frac)
	}

	cumulative := first.Weight / 2.0
	for i := 0; i+1 < len(s.Centroids); i++ {
		left := s.Centroids[i]
		right := s.Centroids[i+1]
		delta := (left.Weight + right.Weight) / 2.0
		if cumulative+delta >= index {
			frac := 0.5
			if delta > 0.0 {
				frac = (index - cumulative) / delta
			}
			return quantileInterpolate(left.Mean, right.Mean, frac)
		}
		cumulative += delta
	}

	last := s.Centroids[len(s.Centroids)-1]
	remaining := total - cumulative
	frac := 1.0
	if remaining > 0.0 {
		frac = ClampF64((index-cumulative)/remaining, 0.0, 1.0)
	}
	return quantileInterpolate(last.Mean, s.Max, frac)
}

func (s *QuantileState) boundWeights() (float64, float64) {
	lower := 0.0
	for _, c := range s.Centroids {
		if c.Mean != s.Min {
			break
		}
		lower += c.Weight
	}
	upper := 0.0
	for i := len(s.Centroids) - 1; i >= 0; i-- {
		if s.Centroids[i].Mean != s.Max {
			break
		}
		upper += s.Centroids[i].Weight
	}
	return lower, upper
}

// CDF returns the empirical cumulative rank in [0.0, 1.0] for observation x,
// handling point-mass / zero-inflated repeated bounds via mid-CDF rank.
func (s *QuantileState) CDF(x float64) float64 {
	if s.Count == 0 || len(s.Centroids) == 0 {
		return 0.5
	}
	if x < s.Min {
		return 0.0
	}
	if x > s.Max {
		return 1.0
	}
	total := 0.0
	for _, c := range s.Centroids {
		total += c.Weight
	}
	if !IsFinite(total) || total <= 0.0 {
		return 0.5
	}
	if s.Max == s.Min {
		return 0.5
	}
	below := 0.0
	equal := 0.0
	for _, c := range s.Centroids {
		if c.Mean == x {
			equal += c.Weight
		} else if c.Mean < x {
			below += c.Weight
		} else {
			break
		}
	}
	if equal > 0.0 {
		return ClampF64((below+0.5*equal)/total, 0.0, 1.0)
	}
	lower, upper := s.boundWeights()
	floor := 0.0
	if lower > 1.0 && x > s.Min {
		floor = lower / total
	}
	ceiling := 1.0
	if upper > 1.0 && x < s.Max {
		ceiling = 1.0 - upper/total
	}
	return math.Max(math.Min(s.interpolatedRank(x, total), ceiling), floor)
}

func (s *QuantileState) interpolatedRank(x, total float64) float64 {
	first := s.Centroids[0]
	if x < first.Mean {
		span := first.Mean - s.Min
		return ((x - s.Min) / span) * (first.Weight / 2.0) / total
	}

	cumulative := first.Weight / 2.0
	for i := 0; i+1 < len(s.Centroids); i++ {
		left := s.Centroids[i]
		right := s.Centroids[i+1]
		delta := (left.Weight + right.Weight) / 2.0
		if x <= right.Mean {
			span := right.Mean - left.Mean
			frac := ClampF64((x-left.Mean)/span, 0.0, 1.0)
			return ClampF64((cumulative+frac*delta)/total, 0.0, 1.0)
		}
		cumulative += delta
	}

	last := s.Centroids[len(s.Centroids)-1]
	span := s.Max - last.Mean
	if span == 0.0 {
		return 1.0
	}
	frac := ClampF64((x-last.Mean)/span, 0.0, 1.0)
	return ClampF64((cumulative+frac*(last.Weight/2.0))/total, 0.0, 1.0)
}

// evalCDFAndQuantiles computes (cdf(x), quantile(0.01), quantile(0.25), quantile(0.75))
// in a single fused centroid sweep.
func (s *QuantileState) evalCDFAndQuantiles(x float64) (cdfRank, p01, p25, p75 float64) {
	if s.Count == 0 || len(s.Centroids) == 0 {
		return 0.5, 0.0, 0.0, 0.0
	}
	total := 0.0
	lowerWeight := 0.0
	atLower := true
	below := 0.0
	equal := 0.0
	for _, c := range s.Centroids {
		total += c.Weight
		if atLower {
			if c.Mean == s.Min {
				lowerWeight += c.Weight
			} else {
				atLower = false
			}
		}
		if c.Mean == x {
			equal += c.Weight
		} else if c.Mean < x {
			below += c.Weight
		}
	}
	if !IsFinite(total) || total <= 0.0 {
		return 0.5, s.Min, s.Min, s.Min
	}
	upperWeight := 0.0
	for i := len(s.Centroids) - 1; i >= 0; i-- {
		if s.Centroids[i].Mean != s.Max {
			break
		}
		upperWeight += s.Centroids[i].Weight
	}

	switch {
	case x < s.Min:
		cdfRank = 0.0
	case x > s.Max:
		cdfRank = 1.0
	case s.Max == s.Min:
		cdfRank = 0.5
	case equal > 0.0:
		cdfRank = ClampF64((below+0.5*equal)/total, 0.0, 1.0)
	default:
		floor := 0.0
		if lowerWeight > 1.0 && x > s.Min {
			floor = lowerWeight / total
		}
		ceiling := 1.0
		if upperWeight > 1.0 && x < s.Max {
			ceiling = 1.0 - upperWeight/total
		}
		cdfRank = math.Max(math.Min(s.interpolatedRank(x, total), ceiling), floor)
	}

	qs := [3]float64{0.01, 0.25, 0.75}
	var out [3]float64
	s.computeQuantilesWithWeights(qs[:], out[:], total, lowerWeight, upperWeight)
	return cdfRank, out[0], out[1], out[2]
}

// Evaluate implements FeatureState.Evaluate, supporting both single ObsNumeric and batch ObsNumericBatch.
// For ObsNumericBatch, evaluates every element and returns the worst-case (highest score) evaluation
// so UpdateGate cannot be bypassed by hiding an outlier inside a benign batch.
func (s *QuantileState) Evaluate(feature string, obs Observation, _ int64, minSamples *uint64, dir ScoreDirection) (*FeatureEval, error) {
	if dir == "" {
		dir = DirectionBoth
	}
	switch obs.Kind {
	case ObsNumeric:
		return s.EvaluateWithDirection(feature, obs.Value, minSamples, dir)
	case ObsNumericBatch:
		if len(obs.BatchValues) == 0 {
			return nil, fmt.Errorf("quantile numeric_batch observation requires at least 1 value")
		}
		if len(obs.BatchValues) > MaxBatchObservations {
			return nil, fmt.Errorf("quantile numeric_batch observation length (%d) exceeds maximum %d", len(obs.BatchValues), MaxBatchObservations)
		}
		var worst *FeatureEval
		for _, v := range obs.BatchValues {
			fe, err := s.EvaluateWithDirection(feature, v, minSamples, dir)
			if err != nil {
				return nil, err
			}
			if worst == nil || fe.Score > worst.Score {
				worst = fe
			}
		}
		if worst.Metrics == nil {
			worst.Metrics = make(map[string]any)
		}
		worst.Metrics["batch_size"] = len(obs.BatchValues)
		return worst, nil
	default:
		return nil, fmt.Errorf("%w: quantile expects numeric or numeric_batch observation, got %s", ErrFeatureTypeMismatch, obs.Kind)
	}
}

// EvaluateValue scores a numeric value against the T-Digest baseline using DirectionBoth.
func (s *QuantileState) EvaluateValue(feature string, value float64, minSamples *uint64) (*FeatureEval, error) {
	return s.EvaluateWithDirection(feature, value, minSamples, DirectionBoth)
}

// EvaluateWithDirection scores a numeric observation against the T-Digest distribution with
// directional tail handling and unit-scale-invariant overshoot/undershoot scoring (CE-8).
func (s *QuantileState) EvaluateWithDirection(feature string, value float64, minSamples *uint64, dir ScoreDirection) (*FeatureEval, error) {
	if err := ValidateSafeF64("observation value", value); err != nil {
		return nil, err
	}
	if dir == "" {
		dir = DirectionBoth
	}

	cdfRank, p01, p25, p75 := s.evalCDFAndQuantiles(value)
	tailProb := math.Min(1.0-cdfRank, cdfRank)
	exceedsMax := s.Count > 0 && value > s.Max
	belowMin := s.Count > 0 && value < s.Min
	exceedsP99 := s.Count >= 10 && value > s.P99
	belowP01 := s.Count >= 10 && value < p01
	iqr := math.Max(p75-p25, 0.0)
	iqrZScore := ClampF64(StandardizedDeviation(value-s.P50, iqr, 0.0)*1.34898, -math.MaxFloat64, math.MaxFloat64)

	var reasons []string
	score := 0.0
	if s.Count >= 5 {
		switch dir {
		case DirectionBoth:
			if exceedsMax {
				span := math.Abs(s.P99 - s.P50)
				scale := span
				if scale <= 0.0 {
					full := math.Abs(s.Max - s.Min)
					if full > 0.0 {
						scale = full
					} else {
						scale = 1.0
					}
				}
				overshoot := math.Min((value-s.Max)/scale, 5.0)
				score = math.Min(0.82+0.036*overshoot, 0.99)
			} else if belowMin {
				span := math.Abs(s.P50 - p01)
				scale := span
				if scale <= 0.0 {
					full := math.Abs(s.Max - s.Min)
					if full > 0.0 {
						scale = full
					} else {
						scale = 1.0
					}
				}
				undershoot := math.Min((s.Min-value)/scale, 5.0)
				score = math.Min(0.82+0.036*undershoot, 0.99)
			} else if cdfRank >= 0.99 || cdfRank <= 0.01 {
				score = 0.80
			} else if cdfRank >= 0.95 || cdfRank <= 0.05 {
				score = 0.55
			} else {
				x := 1.0 - 2.0*tailProb
				x2 := x * x
				score = x2 * x2 * 0.45
			}
		case DirectionUpper:
			if exceedsMax {
				span := math.Abs(s.P99 - s.P50)
				scale := span
				if scale <= 0.0 {
					full := math.Abs(s.Max - s.Min)
					if full > 0.0 {
						scale = full
					} else {
						scale = 1.0
					}
				}
				overshoot := math.Min((value-s.Max)/scale, 5.0)
				score = math.Min(0.82+0.036*overshoot, 0.99)
			} else if cdfRank >= 0.99 {
				score = 0.80
			} else if cdfRank >= 0.95 {
				score = 0.55
			} else if value <= s.P50 || cdfRank <= 0.5 {
				score = 0.0
			} else {
				x := (cdfRank - 0.5) * 2.0
				x2 := x * x
				score = x2 * x2 * 0.45
			}
		case DirectionLower:
			if belowMin {
				span := math.Abs(s.P50 - p01)
				scale := span
				if scale <= 0.0 {
					full := math.Abs(s.Max - s.Min)
					if full > 0.0 {
						scale = full
					} else {
						scale = 1.0
					}
				}
				undershoot := math.Min((s.Min-value)/scale, 5.0)
				score = math.Min(0.82+0.036*undershoot, 0.99)
			} else if cdfRank <= 0.01 {
				score = 0.80
			} else if cdfRank <= 0.05 {
				score = 0.55
			} else if value >= s.P50 || cdfRank >= 0.5 {
				score = 0.0
			} else {
				x := (0.5 - cdfRank) * 2.0
				x2 := x * x
				score = x2 * x2 * 0.45
			}
		}
	}

	checkUpper := dir == DirectionBoth || dir == DirectionUpper
	checkLower := dir == DirectionBoth || dir == DirectionLower

	if checkUpper && exceedsMax && s.Count >= 5 {
		reasons = append(reasons, fmt.Sprintf("exceeds_max (obs=%.2f, max=%.2f, p99=%.2f)", value, s.Max, s.P99))
	} else if checkUpper && exceedsP99 {
		score = math.Max(score, 0.75)
		reasons = append(reasons, fmt.Sprintf("above_p99 (obs=%.2f, p99=%.2f, cdf=%.3f)", value, s.P99, cdfRank))
	} else if checkUpper && s.Count >= 10 && cdfRank >= 0.95 {
		reasons = append(reasons, fmt.Sprintf("above_p95 (obs=%.2f, p95=%.2f, cdf=%.3f)", value, s.P95, cdfRank))
	} else if checkLower && belowMin && s.Count >= 5 {
		reasons = append(reasons, fmt.Sprintf("below_min (obs=%.2f, min=%.2f, p01=%.2f)", value, s.Min, p01))
	} else if checkLower && belowP01 {
		score = math.Max(score, 0.75)
		reasons = append(reasons, fmt.Sprintf("below_p01 (obs=%.2f, p01=%.2f, cdf=%.3f)", value, p01, cdfRank))
	} else if checkLower && s.Count >= 10 && cdfRank <= 0.05 {
		reasons = append(reasons, fmt.Sprintf("below_p05 (obs=%.2f, cdf=%.3f)", value, cdfRank))
	}

	anomalyScore := ClampF64(score, 0.0, 1.0)
	mat := MaturityFromSamples(s.Count, minSamples)
	status := "ok"
	if mat == MaturityCold {
		status = "cold"
	}
	return &FeatureEval{
		Feature:          feature,
		PrimitiveType:    PrimitiveQuantile,
		Status:           status,
		Maturity:         mat,
		EffectiveSamples: s.Count,
		Score:            anomalyScore,
		Severity:         SeverityFromScore(anomalyScore),
		Reasons:          reasons,
		Unscorable:       s.Count < 5,
		InGate:           true,
		Metrics: map[string]any{
			"observed":    value,
			"cdf_rank":    cdfRank,
			"p25":         p25,
			"p50":         s.P50,
			"p75":         p75,
			"iqr":         iqr,
			"iqr_z_score": iqrZScore,
			"p90":         s.P90,
			"p95":         s.P95,
			"p99":         s.P99,
			"min":         s.Min,
			"max":         s.Max,
			"count":       s.Count,
			"exceeds_max": exceedsMax,
			"below_min":   belowMin,
			"direction":   string(dir),
		},
	}, nil
}

func quantileInterpolate(left, right, fraction float64) float64 {
	// Compensated interpolation retains endpoints even when magnitudes are widely separated (CE-13a).
	m, _, _ := CombineMeansFrac(left, 0.0, right, 0.0, ClampF64(fraction, 0.0, 1.0))
	return ClampF64(m, math.Min(left, right), math.Max(left, right))
}

func quantileCountWeight(weight, total, count float64) float64 {
	if total == count || !IsFinite(total) {
		return weight
	}
	return math.Max((weight/total)*count, MinPositiveF64)
}

func quantileKScale(q, compression float64) float64 {
	return (compression / math.Pi) * math.Asin(ClampF64(2.0*q-1.0, -1.0, 1.0))
}
