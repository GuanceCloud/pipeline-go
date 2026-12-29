package modeling

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
)

const (
	DefaultWindowBucketSecs uint64 = 300
	DefaultWindowNumBuckets int    = 12
	MaxAllowedWindowBuckets int    = 288
)

// WindowBucket holds exact Shewchuk-compensated aggregates and taint state for one aligned time bucket.
type WindowBucket struct {
	Count       uint64    `json:"count"`
	Sum         float64   `json:"sum"`
	SumResidual float64   `json:"sum_residual,omitempty"`
	SumTerms    []float64 `json:"sum_terms,omitempty"`
	Tainted     bool      `json:"tainted,omitempty"`
}

func (b *WindowBucket) clone() *WindowBucket {
	if b == nil {
		return nil
	}
	cp := *b
	if len(b.SumTerms) > 0 {
		cp.SumTerms = append([]float64(nil), b.SumTerms...)
	}
	return &cp
}

func (b *WindowBucket) addTo(sum *CompensatedSum) {
	if len(b.SumTerms) == 0 {
		sum.Add(b.SumResidual)
		sum.Add(b.Sum)
	} else {
		sum.Extend(b.SumTerms)
	}
}

func (b *WindowBucket) setSum(sum *CompensatedSum) {
	if len(sum.Terms()) > 2 {
		sum.Compress()
	}
	b.Sum = sum.Value()
	terms := sum.Terms()
	if len(terms) == 0 {
		b.SumResidual = 0.0
		b.SumTerms = nil
		return
	}
	highest := terms[len(terms)-1]
	tail := highest - b.Sum
	for i := len(terms) - 2; i >= 0; i-- {
		tail += terms[i]
	}
	b.SumResidual = tail
	if len(terms) > 2 {
		b.SumTerms = append([]float64(nil), terms...)
	} else {
		b.SumTerms = nil
	}
}

// ValidSumTerms verifies the structural & numerical exactness invariant of stored Shewchuk expansion terms.
func (b *WindowBucket) ValidSumTerms() bool {
	if len(b.SumTerms) == 0 {
		return true
	}
	if len(b.SumTerms) < 3 || len(b.SumTerms) > 40 {
		return false
	}
	for i, t := range b.SumTerms {
		if t == 0.0 || !IsFinite(t) || math.Abs(t) > MaxSafeAccum {
			return false
		}
		if i > 0 && math.Abs(b.SumTerms[i-1]) >= math.Abs(t) {
			return false
		}
	}
	var cs CompensatedSum
	b.addTo(&cs)
	return cs.Value() == b.Sum
}

// RollingWindowState maintains a sliding time-bucketed window with Shewchuk exact summation,
// WindowOnly taint isolation, and scale-invariant negative/subnormal scoring (CE-10, CE-26, PRIM-09).
type RollingWindowState struct {
	BucketSecs  uint64                  `json:"bucket_secs"`
	NumBuckets  int                     `json:"num_buckets"`
	LastTSMS    int64                   `json:"last_ts_ms"`
	WindowCount uint64                  `json:"window_count"`
	WindowSum   float64                 `json:"window_sum"`
	Buckets     map[int64]*WindowBucket `json:"buckets"`
}

type rollingWindowWire struct {
	BucketSecs  uint64                  `json:"bucket_secs"`
	NumBuckets  int                     `json:"num_buckets"`
	LastTSMS    int64                   `json:"last_ts_ms"`
	WindowCount uint64                  `json:"window_count"`
	WindowSum   float64                 `json:"window_sum"`
	Buckets     map[int64]*WindowBucket `json:"buckets"`
}

// MarshalJSON ensures Buckets serializes as {} instead of null when nil.
func (s RollingWindowState) MarshalJSON() ([]byte, error) {
	wire := rollingWindowWire(s)
	if wire.Buckets == nil {
		wire.Buckets = make(map[int64]*WindowBucket)
	}
	return json.Marshal(wire)
}

// NewRollingWindowState constructs a validated RollingWindowState.
func NewRollingWindowState(bucketSecs uint64, numBuckets int) (*RollingWindowState, error) {
	if bucketSecs == 0 || bucketSecs > 86400 {
		return nil, fmt.Errorf("rolling_window bucket_secs must be in 1..=86400")
	}
	if numBuckets <= 0 || numBuckets > MaxAllowedWindowBuckets {
		return nil, fmt.Errorf("rolling_window num_buckets must be in 1..=%d", MaxAllowedWindowBuckets)
	}
	return &RollingWindowState{
		BucketSecs: bucketSecs,
		NumBuckets: numBuckets,
		Buckets:    make(map[int64]*WindowBucket),
	}, nil
}

func (s *RollingWindowState) Type() PrimitiveType        { return PrimitiveRollingWindow }
func (s *RollingWindowState) SampleCount() uint64        { return s.CleanSampleCount() }
func (s *RollingWindowState) MinScorableSamples() uint64 { return 3 }

func (s *RollingWindowState) EstimatedBytes() int {
	total := 192
	for _, b := range s.Buckets {
		if b == nil {
			continue
		}
		total += 124
		if len(b.SumTerms) > 0 {
			total += 15 + len(b.SumTerms)*26
		}
	}
	return total
}

func (s *RollingWindowState) Clone() FeatureState {
	if s == nil {
		return nil
	}
	cp := *s
	cp.Buckets = make(map[int64]*WindowBucket, len(s.Buckets))
	for k, v := range s.Buckets {
		cp.Buckets[k] = v.clone()
	}
	return &cp
}

// Validate enforces structural, capacity, and Shewchuk-term invariants.
func (s *RollingWindowState) Validate() error {
	if s.BucketSecs == 0 || s.BucketSecs > 86400 {
		return fmt.Errorf("rolling_window bucket_secs must be in 1..=86400")
	}
	if s.NumBuckets <= 0 || s.NumBuckets > MaxAllowedWindowBuckets {
		return fmt.Errorf("rolling_window num_buckets must be in 1..=%d", MaxAllowedWindowBuckets)
	}
	if len(s.Buckets) > s.NumBuckets {
		return fmt.Errorf("rolling_window buckets count exceeds num_buckets")
	}
	if !IsFinite(s.WindowSum) || math.Abs(s.WindowSum) > MaxSafeAccum {
		return fmt.Errorf("rolling_window.window_sum must be finite and within safe bounds")
	}
	for _, b := range s.Buckets {
		if b == nil {
			return fmt.Errorf("rolling_window contains nil bucket")
		}
		if !IsFinite(b.Sum) || math.Abs(b.Sum) > MaxSafeAccum {
			return fmt.Errorf("rolling_window.bucket.sum must be finite and within safe bounds")
		}
		if !ValidMeanResidual(b.Sum, b.SumResidual) {
			return fmt.Errorf("invalid rolling_window bucket sum residual")
		}
		if !b.ValidSumTerms() {
			return fmt.Errorf("invalid rolling_window bucket sum terms")
		}
	}
	return nil
}

// AlignBucketSec aligns tsMS (including negative timestamps) to the bucket start epoch second via DivEuclid.
func (s *RollingWindowState) AlignBucketSec(tsMS int64) int64 {
	secs := DivEuclid(tsMS, 1000)
	bs := int64(s.BucketSecs)
	if bs < 1 {
		bs = 1
	}
	return SaturatingMulInt64(DivEuclid(secs, bs), bs)
}

// CutoffBucketSec computes the oldest retained bucket start epoch second for refTSMS.
func (s *RollingWindowState) CutoffBucketSec(refTSMS int64) int64 {
	latest := s.AlignBucketSec(refTSMS)
	nb := s.NumBuckets
	if nb < 1 {
		nb = 1
	}
	bs := int64(s.BucketSecs)
	if bs < 1 {
		bs = 1
	}
	span := SaturatingMulInt64(int64(nb-1), bs)
	return SaturatingSubInt64(latest, span)
}

func (s *RollingWindowState) sortedKeysInRangeDesc(cutoff, latest int64) []int64 {
	keys := make([]int64, 0, len(s.Buckets))
	for k := range s.Buckets {
		if k >= cutoff && k <= latest {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] > keys[j] })
	return keys
}

// Observe records a clean observation into the rolling window.
func (s *RollingWindowState) Observe(value float64, tsMS int64) error {
	return s.observeInner(value, tsMS, false)
}

// ObserveTainted records an observation under gate_behavior: window_only, marking the bucket
// tainted so gated attack bursts accumulate in active totals without poisoning the clean baseline.
func (s *RollingWindowState) ObserveTainted(value float64, tsMS int64) error {
	return s.observeInner(value, tsMS, true)
}

func (s *RollingWindowState) observeInner(value float64, tsMS int64, taint bool) error {
	if err := ValidateSafeF64("window observation value", value); err != nil {
		return err
	}
	if s.Buckets == nil {
		s.Buckets = make(map[int64]*WindowBucket)
	}
	nextLastTS := tsMS
	if len(s.Buckets) > 0 && s.LastTSMS > nextLastTS {
		nextLastTS = s.LastTSMS
	}
	bucketStart := s.AlignBucketSec(tsMS)
	cutoff := s.CutoffBucketSec(nextLastTS)
	latest := s.AlignBucketSec(nextLastTS)
	capB := s.NumBuckets
	if capB < 1 {
		capB = 1
	}
	if capB > MaxAllowedWindowBuckets {
		capB = MaxAllowedWindowBuckets
	}

	var newBucketSum *CompensatedSum
	if bucketStart >= cutoff && bucketStart <= latest {
		var cs CompensatedSum
		if b, ok := s.Buckets[bucketStart]; ok && b != nil {
			b.addTo(&cs)
		}
		cs.Add(value)
		proposed := cs.Value()
		if !IsFinite(proposed) || math.Abs(proposed) > MaxSafeAccum {
			return fmt.Errorf("window bucket sum overflowed safe finite float range")
		}
		newBucketSum = &cs
	}

	var totalCount uint64
	var totalSum CompensatedSum
	kept := 0
	targetAccounted := newBucketSum == nil

	descKeys := s.sortedKeysInRangeDesc(cutoff, latest)
	for _, bStart := range descKeys {
		if kept >= capB {
			break
		}
		if !targetAccounted && bucketStart > bStart {
			if newBucketSum != nil {
				totalCount = SaturatingAddUint64(totalCount, 1)
				totalSum.Extend(newBucketSum.Terms())
				kept++
				targetAccounted = true
				if kept >= capB {
					break
				}
			}
		}
		b := s.Buckets[bStart]
		if newBucketSum != nil && bStart == bucketStart {
			targetAccounted = true
			totalCount = SaturatingAddUint64(SaturatingAddUint64(totalCount, b.Count), 1)
			totalSum.Extend(newBucketSum.Terms())
		} else {
			totalCount = SaturatingAddUint64(totalCount, b.Count)
			b.addTo(&totalSum)
		}
		kept++
	}
	if !targetAccounted && kept < capB && newBucketSum != nil {
		totalCount = SaturatingAddUint64(totalCount, 1)
		totalSum.Extend(newBucketSum.Terms())
	}
	totalSumVal := totalSum.Value()
	if !IsFinite(totalSumVal) || math.Abs(totalSumVal) > MaxSafeAccum {
		return fmt.Errorf("rolling_window total window_sum overflowed safe finite float range")
	}

	if newBucketSum != nil {
		entry, ok := s.Buckets[bucketStart]
		if !ok || entry == nil {
			entry = &WindowBucket{}
			s.Buckets[bucketStart] = entry
		}
		entry.Count = SaturatingAddUint64(entry.Count, 1)
		entry.setSum(newBucketSum)
		if taint {
			entry.Tainted = true
		}
	}
	for k := range s.Buckets {
		if k < cutoff || k > latest {
			delete(s.Buckets, k)
		}
	}
	if len(s.Buckets) > capB {
		allKeys := make([]int64, 0, len(s.Buckets))
		for k := range s.Buckets {
			allKeys = append(allKeys, k)
		}
		sort.Slice(allKeys, func(i, j int) bool { return allKeys[i] < allKeys[j] })
		for len(s.Buckets) > capB && len(allKeys) > 0 {
			delete(s.Buckets, allKeys[0])
			allKeys = allKeys[1:]
		}
	}
	s.LastTSMS = nextLastTS
	s.WindowCount = totalCount
	s.WindowSum = totalSumVal
	return nil
}

// ActiveTotals returns (active_count, active_sum, active_buckets) across non-expired buckets at refTSMS.
func (s *RollingWindowState) ActiveTotals(refTSMS int64) (uint64, float64, int) {
	effectiveRef := refTSMS
	if s.LastTSMS > effectiveRef {
		effectiveRef = s.LastTSMS
	}
	cutoff := s.CutoffBucketSec(effectiveRef)
	latest := s.AlignBucketSec(effectiveRef)
	capB := s.NumBuckets
	if capB < 1 {
		capB = 1
	}
	if capB > MaxAllowedWindowBuckets {
		capB = MaxAllowedWindowBuckets
	}
	descKeys := s.sortedKeysInRangeDesc(cutoff, latest)
	if len(descKeys) > capB {
		descKeys = descKeys[:capB]
	}
	var count uint64
	var sum CompensatedSum
	for _, k := range descKeys {
		b := s.Buckets[k]
		count = SaturatingAddUint64(count, b.Count)
		b.addTo(&sum)
	}
	return count, sum.Value(), len(descKeys)
}

// CleanSampleCount returns the total observation count across non-tainted buckets.
func (s *RollingWindowState) CleanSampleCount() uint64 {
	var total uint64
	for _, b := range s.Buckets {
		if b != nil && !b.Tainted {
			total = SaturatingAddUint64(total, b.Count)
		}
	}
	return total
}

// IsScorable returns true when at least 2 clean observations span at least 2 clean active buckets.
func (s *RollingWindowState) IsScorable(evalTSMS int64) bool {
	effectiveRef := evalTSMS
	if s.LastTSMS > effectiveRef {
		effectiveRef = s.LastTSMS
	}
	cutoff := s.CutoffBucketSec(effectiveRef)
	latest := s.AlignBucketSec(effectiveRef)
	capB := s.NumBuckets
	if capB < 1 {
		capB = 1
	}
	if capB > MaxAllowedWindowBuckets {
		capB = MaxAllowedWindowBuckets
	}
	descKeys := s.sortedKeysInRangeDesc(cutoff, latest)
	if len(descKeys) > capB {
		descKeys = descKeys[:capB]
	}
	var cleanCnt uint64
	cleanBuckets := 0
	for _, k := range descKeys {
		b := s.Buckets[k]
		if !b.Tainted {
			cleanCnt = SaturatingAddUint64(cleanCnt, b.Count)
			cleanBuckets++
			if cleanCnt >= 2 && cleanBuckets >= 2 {
				return true
			}
		}
	}
	return false
}

func (s *RollingWindowState) fusedEvalTotals(evalTSMS int64) (activeCnt uint64, activeSum float64, activeBuckets int, allCleanCnt uint64, cleanSum float64, cleanBuckets int) {
	effectiveRef := evalTSMS
	if s.LastTSMS > effectiveRef {
		effectiveRef = s.LastTSMS
	}
	cutoff := s.CutoffBucketSec(effectiveRef)
	latest := s.AlignBucketSec(effectiveRef)
	curBucket := s.AlignBucketSec(evalTSMS)
	capB := s.NumBuckets
	if capB < 1 {
		capB = 1
	}
	if capB > MaxAllowedWindowBuckets {
		capB = MaxAllowedWindowBuckets
	}
	descKeys := s.sortedKeysInRangeDesc(cutoff, latest)
	if len(descKeys) > capB {
		descKeys = descKeys[:capB]
	}

	var activeCS, priorCS, allCleanCS CompensatedSum
	priorBuckets := 0
	allCleanBuckets := 0

	for _, bSec := range descKeys {
		b := s.Buckets[bSec]
		activeCnt = SaturatingAddUint64(activeCnt, b.Count)
		b.addTo(&activeCS)
		activeBuckets++
		if !b.Tainted {
			allCleanCnt = SaturatingAddUint64(allCleanCnt, b.Count)
			b.addTo(&allCleanCS)
			allCleanBuckets++
			if bSec != curBucket {
				b.addTo(&priorCS)
				priorBuckets++
			}
		}
	}
	if priorBuckets >= 2 {
		return activeCnt, activeCS.Value(), activeBuckets, allCleanCnt, priorCS.Value(), priorBuckets
	}
	return activeCnt, activeCS.Value(), activeBuckets, allCleanCnt, allCleanCS.Value(), allCleanBuckets
}

// Merge implements FeatureState.Merge.
func (s *RollingWindowState) Merge(other FeatureState) error {
	if other == nil {
		return fmt.Errorf("%w: expected %s, got nil", ErrFeatureTypeMismatch, s.Type())
	}
	o, ok := other.(*RollingWindowState)
	if !ok {
		return fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, s.Type(), other.Type())
	}
	if o == nil {
		return fmt.Errorf("%w: expected %s, got nil", ErrFeatureTypeMismatch, s.Type())
	}
	return s.MergeWindow(o)
}

// MergeWindow algebraically merges two RollingWindowStates using exact Shewchuk expansion addition.
func (s *RollingWindowState) MergeWindow(other *RollingWindowState) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if other == nil {
		return nil
	}
	if err := other.Validate(); err != nil {
		return err
	}
	if s.BucketSecs != other.BucketSecs || s.NumBuckets != other.NumBuckets {
		return fmt.Errorf("cannot merge rolling_window states with different bucket_secs or num_buckets")
	}
	if len(other.Buckets) == 0 {
		return nil
	}
	nextLastTS := other.LastTSMS
	if len(s.Buckets) > 0 && s.LastTSMS > nextLastTS {
		nextLastTS = s.LastTSMS
	}
	latest := s.AlignBucketSec(nextLastTS)
	cutoff := s.CutoffBucketSec(nextLastTS)

	merged := make(map[int64]*WindowBucket)
	for k, v := range s.Buckets {
		if v != nil && k >= cutoff && k <= latest {
			merged[k] = v.clone()
		}
	}
	for k, ob := range other.Buckets {
		if ob == nil || k < cutoff || k > latest {
			continue
		}
		entry, ok := merged[k]
		if !ok {
			entry = &WindowBucket{}
			merged[k] = entry
		}
		var nextCS CompensatedSum
		entry.addTo(&nextCS)
		ob.addTo(&nextCS)
		proposed := nextCS.Value()
		if !IsFinite(proposed) || math.Abs(proposed) > MaxSafeAccum {
			return fmt.Errorf("rolling_window bucket sum overflowed safe finite float range")
		}
		entry.Count = SaturatingAddUint64(entry.Count, ob.Count)
		entry.setSum(&nextCS)
		entry.Tainted = entry.Tainted || ob.Tainted
	}
	capB := s.NumBuckets
	if capB < 1 {
		capB = 1
	}
	if capB > MaxAllowedWindowBuckets {
		capB = MaxAllowedWindowBuckets
	}
	if len(merged) > capB {
		keys := make([]int64, 0, len(merged))
		for k := range merged {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		for len(merged) > capB && len(keys) > 0 {
			delete(merged, keys[0])
			keys = keys[1:]
		}
	}
	descKeys := make([]int64, 0, len(merged))
	for k := range merged {
		descKeys = append(descKeys, k)
	}
	sort.Slice(descKeys, func(i, j int) bool { return descKeys[i] > descKeys[j] })
	var totalCount uint64
	var totalCS CompensatedSum
	for _, k := range descKeys {
		b := merged[k]
		totalCount = SaturatingAddUint64(totalCount, b.Count)
		b.addTo(&totalCS)
	}
	totalSum := totalCS.Value()
	if !IsFinite(totalSum) || math.Abs(totalSum) > MaxSafeAccum {
		return fmt.Errorf("rolling_window total window_sum overflowed safe finite float range")
	}

	s.Buckets = merged
	s.LastTSMS = nextLastTS
	s.WindowCount = totalCount
	s.WindowSum = totalSum
	return nil
}

// Evaluate implements FeatureState.Evaluate.
func (s *RollingWindowState) Evaluate(feature string, obs Observation, evalTSMS int64, minSamples *uint64, dir ScoreDirection) (*FeatureEval, error) {
	if obs.Kind != ObsNumeric {
		return nil, fmt.Errorf("%w: rolling_window expects numeric observation, got %s", ErrFeatureTypeMismatch, obs.Kind)
	}
	if dir == "" {
		dir = DirectionUpper
	}
	return s.EvaluateValue(feature, obs.Value, evalTSMS, minSamples, dir)
}

// EvaluateValue scores value against the clean bucket average with CE-10/CE-26 negative & subnormal safety.
func (s *RollingWindowState) EvaluateValue(feature string, value float64, evalTSMS int64, minSamples *uint64, dir ScoreDirection) (*FeatureEval, error) {
	if err := ValidateSafeF64("observation value", value); err != nil {
		return nil, err
	}
	if dir == "" {
		dir = DirectionUpper
	}
	activeCount, activeSum, activeBuckets, cleanCount, cleanSum, cleanBuckets := s.fusedEvalTotals(evalTSMS)
	avgPerBucket := 0.0
	if cleanBuckets > 0 {
		avgPerBucket = cleanSum / float64(cleanBuckets)
	}
	nClean := float64(cleanBuckets)

	// Scale directly against cleanSum (never dividing by avgPerBucket first) to prevent CE-10 NaN
	// and CE-26 subnormal collapse when cleanSum / nClean underflows to +-0.0.
	var ratio float64
	if cleanSum > 0.0 {
		if value == 0.0 {
			ratio = 0.0
		} else {
			ratio = ClampF64((value/cleanSum)*nClean, -math.MaxFloat64, math.MaxFloat64)
		}
	} else if cleanSum < 0.0 {
		absSum := math.Abs(cleanSum)
		ratio = ClampF64(2.0+(value/absSum)*nClean, -math.MaxFloat64, math.MaxFloat64)
	} else if value > 0.0 {
		ratio = 4.0
	} else {
		ratio = 1.0
	}

	var reasons []string
	checkUpper := dir == DirectionBoth || dir == DirectionUpper
	checkLower := dir == DirectionBoth || dir == DirectionLower

	upperScore := 0.0
	if checkUpper && cleanBuckets >= 2 {
		switch {
		case ratio >= 5.0:
			reasons = append(reasons, fmt.Sprintf("rolling_window_surge (obs=%.2f, avg_bucket=%.2f, ratio=%.2fx)", value, avgPerBucket, ratio))
			upperScore = 0.88
		case ratio >= 3.0:
			reasons = append(reasons, fmt.Sprintf("rolling_window_elevated (obs=%.2f, avg_bucket=%.2f, ratio=%.2fx)", value, avgPerBucket, ratio))
			upperScore = 0.62
		case ratio >= 2.0:
			upperScore = 0.35
		case ratio > 1.0:
			upperScore = 0.05
		}
	}

	lowerScore := 0.0
	if checkLower && cleanBuckets >= 2 && cleanSum != 0.0 {
		if cleanSum > 0.0 {
			switch {
			case ratio <= 0.10:
				reasons = append(reasons, fmt.Sprintf("rolling_window_drop (obs=%.2f, avg_bucket=%.2f, ratio=%.2fx)", value, avgPerBucket, ratio))
				lowerScore = 0.88
			case ratio <= 0.25:
				reasons = append(reasons, fmt.Sprintf("rolling_window_low (obs=%.2f, avg_bucket=%.2f, ratio=%.2fx)", value, avgPerBucket, ratio))
				lowerScore = 0.62
			case ratio <= 0.50:
				lowerScore = 0.35
			case ratio < 1.0:
				lowerScore = 0.05
			}
		} else {
			absSum := math.Abs(cleanSum)
			shortfall := ClampF64(-1.0-(value/absSum)*nClean, -math.MaxFloat64, math.MaxFloat64)
			switch {
			case shortfall >= 4.0:
				reasons = append(reasons, fmt.Sprintf("rolling_window_drop (obs=%.2f, avg_bucket=%.2f)", value, avgPerBucket))
				lowerScore = 0.88
			case shortfall >= 2.0:
				reasons = append(reasons, fmt.Sprintf("rolling_window_low (obs=%.2f, avg_bucket=%.2f)", value, avgPerBucket))
				lowerScore = 0.62
			case shortfall >= 1.0:
				lowerScore = 0.35
			case shortfall > 0.0:
				lowerScore = 0.05
			}
		}
	}

	anomalyScore := 0.0
	if cleanBuckets >= 2 {
		anomalyScore = math.Max(upperScore, lowerScore)
	}
	mat := MaturityFromSamples(cleanCount, minSamples)
	status := "ok"
	if mat == MaturityCold {
		status = "cold"
	}
	return &FeatureEval{
		Feature:          feature,
		PrimitiveType:    PrimitiveRollingWindow,
		Status:           status,
		Maturity:         mat,
		EffectiveSamples: cleanCount,
		Score:            anomalyScore,
		Severity:         SeverityFromScore(anomalyScore),
		Reasons:          reasons,
		Unscorable:       !s.IsScorable(evalTSMS),
		InGate:           true,
		Metrics: map[string]any{
			"observed":               value,
			"active_window_count":    activeCount,
			"active_window_sum":      activeSum,
			"active_buckets":         activeBuckets,
			"clean_baseline_buckets": cleanBuckets,
			"avg_per_bucket":         avgPerBucket,
			"ratio_to_bucket_avg":    ratio,
			"bucket_secs":            s.BucketSecs,
			"num_buckets":            s.NumBuckets,
			"direction":              string(dir),
		},
	}, nil
}
