package modeling

import (
	"fmt"
	"math"
)

// NumericStatsState tracks Welford online mean/variance with compensated residuals,
// optional Winsorization (clamp_sigma), and optional continuous-time Kish exponential decay (PRIM-01..05).
type NumericStatsState struct {
	Count             uint64   `json:"count"`
	Mean              float64  `json:"mean"`
	MeanResidual      float64  `json:"mean_residual,omitempty"`
	M2                float64  `json:"m2"`
	StdDev            float64  `json:"std_dev"`
	Min               float64  `json:"min"`
	Max               float64  `json:"max"`
	LastValue         float64  `json:"last_value"`
	LastTSMS          int64    `json:"last_ts_ms"`
	ClampedCount      uint64   `json:"clamped_count"`
	DecayHalfLifeSecs *float64 `json:"decay_half_life_secs,omitempty"`
	EffectiveWeight   float64  `json:"effective_weight,omitempty"`
	EffectiveWeightSq float64  `json:"effective_weight_sq,omitempty"`
	WeightCorrection  float64  `json:"weight_correction,omitempty"`
}

// NewNumericStatsState constructs a fresh NumericStatsState with optional decay half-life.
func NewNumericStatsState(decayHalfLifeSecs *float64) (*NumericStatsState, error) {
	if decayHalfLifeSecs != nil {
		if err := validateNumericDecayHalfLife(*decayHalfLifeSecs); err != nil {
			return nil, err
		}
		hl := *decayHalfLifeSecs
		return &NumericStatsState{DecayHalfLifeSecs: &hl}, nil
	}
	return &NumericStatsState{}, nil
}

func validateNumericDecayHalfLife(hl float64) error {
	if !IsFinite(hl) || hl <= 0.0 || hl > float64(MaxTTLSecs) {
		return fmt.Errorf("numeric_stats decay_half_life_secs must be finite and in (0, %d]", MaxTTLSecs)
	}
	return nil
}

func kishEffectiveSamples(weight, weightSq float64, count uint64) float64 {
	if weight <= 0.0 {
		return float64(count)
	}
	var w2 float64
	if weightSq > 0.0 {
		w2 = math.Min(weightSq, weight*weight)
	} else if count > 1 {
		w2 = (weight * weight) / float64(count)
	} else {
		w2 = weight * weight
	}
	if w2 > 0.0 {
		maxN := float64(count)
		if maxN < 1.0 {
			maxN = 1.0
		}
		return ClampF64(weight*weight/w2, 1.0, maxN)
	}
	return float64(count)
}

func floatPtrEqual(a, b *float64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func (s *NumericStatsState) Type() PrimitiveType        { return PrimitiveNumericStats }
func (s *NumericStatsState) SampleCount() uint64        { return s.Count }
func (s *NumericStatsState) MinScorableSamples() uint64 { return 3 }
func (s *NumericStatsState) IsScorable(_ int64) bool    { return s.Count >= 3 }
func (s *NumericStatsState) EstimatedBytes() int        { return 364 }

func (s *NumericStatsState) Clone() FeatureState {
	if s == nil {
		return nil
	}
	cp := *s
	if s.DecayHalfLifeSecs != nil {
		hl := *s.DecayHalfLifeSecs
		cp.DecayHalfLifeSecs = &hl
	}
	return &cp
}

func (s *NumericStatsState) hasValidWeightCorrection() bool {
	return (s.WeightCorrection == 0.0 || s.DecayHalfLifeSecs != nil) &&
		ValidWeightCorrection(s.WeightCorrection, s.Count, s.EffectiveWeight)
}

func (s *NumericStatsState) resolvedWeightSq(prevW float64) float64 {
	if s.EffectiveWeightSq > 0.0 {
		return math.Min(s.EffectiveWeightSq, prevW*prevW)
	}
	if s.Count > 1 && prevW > 0.0 {
		return (prevW * prevW) / float64(s.Count)
	}
	return prevW * prevW
}

func (s *NumericStatsState) resolvedWeightCorrection() float64 {
	return ResolveWeightCorrection(
		s.WeightCorrection,
		s.Count,
		s.EffectiveWeight,
		s.EffectiveWeightSq,
		s.M2,
		s.StdDev,
	)
}

// ScoringStdDev returns the active standard deviation, recovering from legacy subnormal zero caches (PRIM-01).
func (s *NumericStatsState) ScoringStdDev() float64 {
	if s.DecayHalfLifeSecs != nil && s.EffectiveWeight > 0.0 {
		if s.StdDev == 0.0 && s.M2 > 0.0 {
			return StdDevFromM2(s.M2, s.EffectiveWeight*s.resolvedWeightCorrection())
		}
		return s.StdDev
	}
	return RecoverSampleStdDev(s.StdDev, s.M2, s.Count)
}

// Validate checks all structural and finite-float invariants on NumericStatsState.
func (s *NumericStatsState) Validate() error {
	if err := ValidateSafeF64("numeric_stats.mean", s.Mean); err != nil {
		return err
	}
	if err := ValidateSafeF64("numeric_stats.min", s.Min); err != nil {
		return err
	}
	if err := ValidateSafeF64("numeric_stats.max", s.Max); err != nil {
		return err
	}
	if err := ValidateSafeF64("numeric_stats.last_value", s.LastValue); err != nil {
		return err
	}
	if !ValidMeanResidual(s.Mean, s.MeanResidual) {
		return fmt.Errorf("numeric_stats: invalid mean residual")
	}
	if !IsFinite(s.M2) || s.M2 < 0.0 || s.M2 > MaxSafeAccum ||
		!IsFinite(s.StdDev) || s.StdDev < 0.0 || s.StdDev > MaxSafeStd ||
		!IsFinite(s.EffectiveWeight) || s.EffectiveWeight < 0.0 || s.EffectiveWeight > MaxSafeFinite ||
		!IsFinite(s.EffectiveWeightSq) || s.EffectiveWeightSq < 0.0 || s.EffectiveWeightSq > MaxSafeAccum ||
		!s.hasValidWeightCorrection() {
		return fmt.Errorf("numeric_stats: m2/std_dev/effective_weight out of safe finite bounds")
	}
	if !ValidWeightSquare(s.EffectiveWeight, s.EffectiveWeightSq) {
		return fmt.Errorf("numeric_stats: effective_weight_sq cannot exceed effective_weight^2")
	}
	if s.DecayHalfLifeSecs != nil {
		if err := validateNumericDecayHalfLife(*s.DecayHalfLifeSecs); err != nil {
			return err
		}
	}
	if s.Count > 0 && s.Min > s.Max {
		return fmt.Errorf("numeric_stats: min must be <= max")
	}
	if s.Count <= 1 && s.M2 > 0.0 {
		return fmt.Errorf("numeric_stats: m2 must be 0 when count <= 1")
	}
	if s.Count == 1 {
		tol := 1e-6 * math.Max(math.Abs(s.Min), 1.0)
		if s.Min != s.Max || math.Abs(s.Mean-s.Min) > tol {
			return fmt.Errorf("numeric_stats: count == 1 requires min == max == mean")
		}
	}
	if s.Count > 0 {
		tol := 1e-6 * math.Max(math.Max(math.Abs(s.Max), math.Abs(s.Min)), 1.0)
		if s.Mean < s.Min-tol || s.Mean > s.Max+tol {
			return fmt.Errorf("numeric_stats: mean must lie within [min, max]")
		}
	}
	return nil
}

// Observe incorporates a single observation without Winsorization or decay overrides.
func (s *NumericStatsState) Observe(value float64, tsMS int64) error {
	return s.ObserveWithOptions(value, tsMS, nil, nil)
}

// ObserveWithClamp incorporates a single observation with optional Winsorization clampSigma.
func (s *NumericStatsState) ObserveWithClamp(value float64, tsMS int64, clampSigma *float64) error {
	return s.ObserveWithOptions(value, tsMS, clampSigma, nil)
}

// ObserveWithOptions updates Welford moments with optional Winsorization (clampSigma)
// and continuous-time Kish exponential decay (decayHalfLifeSecs).
func (s *NumericStatsState) ObserveWithOptions(value float64, tsMS int64, clampSigma, decayHalfLifeSecs *float64) error {
	if err := ValidateSafeF64("value", value); err != nil {
		return err
	}
	effHL := decayHalfLifeSecs
	if effHL == nil {
		effHL = s.DecayHalfLifeSecs
	}
	if effHL != nil {
		if err := validateNumericDecayHalfLife(*effHL); err != nil {
			return err
		}
	}

	clampReady := false
	if effHL != nil {
		if s.Count >= 10 {
			hl := *effHL
			prevW := s.EffectiveWeight
			if prevW <= 0.0 {
				prevW = float64(s.Count)
			}
			prevW2 := s.resolvedWeightSq(prevW)
			gamma := 1.0
			if tsMS >= s.LastTSMS {
				dtSecs := float64(SaturatingSubInt64(tsMS, s.LastTSMS)) / 1000.0
				gamma = math.Exp2(-ClampF64(dtSecs/hl, 0.0, 1000.0))
			}
			dw := prevW * gamma
			nEff := kishEffectiveSamples(prevW, prevW2, s.Count)
			clampReady = math.Min(dw, nEff) >= 10.0
		}
	} else {
		clampReady = s.Count >= 10
	}

	effectiveValue := value
	var clampedInc uint64
	if clampSigma != nil {
		k := *clampSigma
		if !IsFinite(k) || k < 1.0 {
			return fmt.Errorf("clamp_sigma must be finite and >= 1.0")
		}
		sd := s.ScoringStdDev()
		if clampReady && sd > 0.0 {
			lo := s.Mean + (s.MeanResidual - k*sd)
			hi := s.Mean + (s.MeanResidual + k*sd)
			if value < lo {
				effectiveValue = lo
				clampedInc = 1
			} else if value > hi {
				effectiveValue = hi
				clampedInc = 1
			}
		}
	}

	wasEmpty := s.Count == 0
	if wasEmpty {
		s.Count = 1
		s.ClampedCount = SaturatingAddUint64(s.ClampedCount, clampedInc)
		s.Mean = effectiveValue
		s.MeanResidual = 0.0
		s.M2 = 0.0
		s.StdDev = 0.0
		s.WeightCorrection = 0.0
		s.Min = effectiveValue
		s.Max = effectiveValue
		if effHL != nil {
			hl := *effHL
			s.DecayHalfLifeSecs = &hl
			s.EffectiveWeight = 1.0
			s.EffectiveWeightSq = 1.0
		} else {
			s.DecayHalfLifeSecs = nil
		}
	} else if effHL != nil {
		hl := *effHL
		nextCount, ok := CheckedAddUint64(s.Count, 1)
		if !ok {
			return fmt.Errorf("numeric_stats sample count overflowed uint64")
		}
		prevW := s.EffectiveWeight
		if prevW <= 0.0 {
			prevW = float64(s.Count)
		}
		prevW2 := s.resolvedWeightSq(prevW)
		var decayedW, decayedW2, decayedM2, obsW, gammaHist float64
		if tsMS >= s.LastTSMS {
			dtSecs := float64(SaturatingSubInt64(tsMS, s.LastTSMS)) / 1000.0
			gamma := math.Exp2(-ClampF64(dtSecs/hl, 0.0, 1000.0))
			decayedW = prevW * gamma
			decayedW2 = prevW2 * gamma * gamma
			decayedM2 = s.M2 * gamma
			obsW = 1.0
			gammaHist = gamma
		} else {
			dtSecs := float64(SaturatingSubInt64(s.LastTSMS, tsMS)) / 1000.0
			obsW = math.Exp2(-ClampF64(dtSecs/hl, 0.0, 1000.0))
			decayedW = prevW
			decayedW2 = prevW2
			decayedM2 = s.M2
			gammaHist = 1.0
		}
		if obsW <= 0.0 {
			hlCopy := hl
			s.DecayHalfLifeSecs = &hlCopy
			s.Count = nextCount
			s.ClampedCount = SaturatingAddUint64(s.ClampedCount, clampedInc)
			return nil
		}
		nextW := decayedW + obsW
		nextW2 := decayedW2 + obsW*obsW
		newMean, residual, delta := CombineMeans(s.Mean, s.MeanResidual, decayedW, effectiveValue, 0.0, obsW)
		rawM2, newStd, correction := MergeWeightedMoments(decayedM2, delta, decayedW, s.resolvedWeightCorrection(), obsW, 0.0)
		if !IsFinite(newMean) || math.Abs(newMean) > MaxSafeFinite ||
			!IsFinite(rawM2) || rawM2 < 0.0 || rawM2 > MaxSafeAccum ||
			!IsFinite(newStd) || newStd < 0.0 || newStd > MaxSafeStd ||
			!IsFinite(nextW) || nextW > MaxSafeFinite ||
			!IsFinite(nextW2) || nextW2 > MaxSafeAccum {
			return fmt.Errorf("numeric_stats decayed observation overflowed safe finite float range")
		}
		hlCopy := hl
		s.DecayHalfLifeSecs = &hlCopy
		s.Count = nextCount
		s.EffectiveWeight = math.Max(nextW, MinPositiveF64)
		s.EffectiveWeightSq = ClampWeightSq(nextW2, s.EffectiveWeight)
		s.WeightCorrection = correction
		s.ClampedCount = SaturatingAddUint64(s.ClampedCount, clampedInc)
		s.Mean = newMean
		s.MeanResidual = residual
		s.M2 = math.Max(rawM2, 0.0)
		s.StdDev = newStd
		if gammaHist < 1.0 {
			relaxedMin := newMean - gammaHist*math.Max(newMean-s.Min, 0.0)
			relaxedMax := newMean + gammaHist*math.Max(s.Max-newMean, 0.0)
			s.Min = math.Min(math.Min(relaxedMin, effectiveValue), newMean)
			s.Max = math.Max(math.Max(relaxedMax, effectiveValue), newMean)
		} else {
			if effectiveValue < s.Min {
				s.Min = effectiveValue
			}
			if effectiveValue > s.Max {
				s.Max = effectiveValue
			}
		}
	} else {
		nextCount, ok := CheckedAddUint64(s.Count, 1)
		if !ok {
			return fmt.Errorf("numeric_stats sample count overflowed uint64")
		}
		newMean, residual, delta := CombineMeansFrac(s.Mean, s.MeanResidual, effectiveValue, 0.0, 1.0/float64(nextCount))
		rawM2 := s.M2 + delta*delta*(float64(s.Count)/float64(nextCount))
		newStd := SampleStdDev(rawM2, nextCount)
		if !IsFinite(newMean) || math.Abs(newMean) > MaxSafeFinite ||
			!IsFinite(rawM2) || rawM2 < 0.0 || rawM2 > MaxSafeAccum ||
			!IsFinite(newStd) || newStd < 0.0 || newStd > MaxSafeStd {
			return fmt.Errorf("numeric_stats observation overflowed safe finite float range")
		}
		s.Count = nextCount
		s.ClampedCount = SaturatingAddUint64(s.ClampedCount, clampedInc)
		s.Mean = newMean
		s.MeanResidual = residual
		s.M2 = math.Max(rawM2, 0.0)
		s.StdDev = newStd
		if effectiveValue < s.Min {
			s.Min = effectiveValue
		}
		if effectiveValue > s.Max {
			s.Max = effectiveValue
		}
	}

	if wasEmpty || tsMS >= s.LastTSMS {
		s.LastValue = value
		s.LastTSMS = tsMS
	}
	return nil
}

// ObserveBatch merges pre-aggregated batch statistics via Chan's parallel Welford formula.
func (s *NumericStatsState) ObserveBatch(batchCount uint64, batchMean, batchM2, batchMin, batchMax, batchLast float64, tsMS int64) error {
	return s.mergeBatch(batchCount, batchMean, 0.0, batchM2, batchMin, batchMax, batchLast, tsMS)
}

func (s *NumericStatsState) mergeBatch(batchCount uint64, batchMean, batchResidual, batchM2, batchMin, batchMax, batchLast float64, tsMS int64) error {
	if batchCount == 0 {
		return fmt.Errorf("observe_numeric_batch requires count > 0")
	}
	if err := ValidateSafeF64("mean", batchMean); err != nil {
		return err
	}
	if !ValidMeanResidual(batchMean, batchResidual) {
		return fmt.Errorf("invalid numeric mean residual")
	}
	if !IsFinite(batchM2) || batchM2 < 0.0 || batchM2 > MaxSafeAccum {
		return fmt.Errorf("batch m2 must be finite and in [0, 1e250]")
	}
	if err := ValidateSafeF64("min", batchMin); err != nil {
		return err
	}
	if err := ValidateSafeF64("max", batchMax); err != nil {
		return err
	}
	if err := ValidateSafeF64("last", batchLast); err != nil {
		return err
	}
	if batchMin > batchMax {
		return fmt.Errorf("batch min must be <= batch max")
	}
	if batchCount == 1 {
		if batchM2 > 0.0 {
			return fmt.Errorf("batch m2 must be 0 when batch count == 1")
		}
		tol1 := 1e-6 * math.Max(math.Abs(batchMin), 1.0)
		if batchMin != batchMax || math.Abs(batchMean-batchMin) > tol1 {
			return fmt.Errorf("batch count == 1 requires min == max == mean")
		}
	}
	tol := 1e-6 * math.Max(math.Max(math.Abs(batchMin), math.Abs(batchMax)), 1.0)
	if batchMean < batchMin-tol || batchMean > batchMax+tol {
		return fmt.Errorf("batch mean must lie within [batch min, batch max]")
	}

	if s.DecayHalfLifeSecs != nil {
		hl := *s.DecayHalfLifeSecs
		batchW := math.Max(float64(batchCount), MinPositiveF64)
		batchState := &NumericStatsState{
			Count:             batchCount,
			Mean:              batchMean,
			MeanResidual:      batchResidual,
			M2:                batchM2,
			StdDev:            SampleStdDev(batchM2, batchCount),
			Min:               batchMin,
			Max:               batchMax,
			LastValue:         batchLast,
			LastTSMS:          tsMS,
			DecayHalfLifeSecs: &hl,
			EffectiveWeight:   batchW,
			EffectiveWeightSq: batchW,
			WeightCorrection:  float64(batchCount-1) / batchW,
		}
		return s.MergeNumeric(batchState)
	}

	wasEmpty := s.Count == 0
	if wasEmpty {
		s.Count = batchCount
		s.Mean = batchMean
		s.MeanResidual = batchResidual
		s.M2 = batchM2
		s.StdDev = SampleStdDev(s.M2, s.Count)
		s.Min = batchMin
		s.Max = batchMax
	} else {
		nextCount, ok := CheckedAddUint64(s.Count, batchCount)
		if !ok {
			return fmt.Errorf("numeric_stats merged count overflowed uint64")
		}
		nA := float64(s.Count)
		nB := float64(batchCount)
		total := nA + nB
		fracB := nB / total
		newMean, residual, delta := CombineMeans(s.Mean, s.MeanResidual, nA, batchMean, batchResidual, nB)
		newM2 := s.M2 + batchM2 + delta*delta*(nA*fracB)
		if !IsFinite(newMean) || math.Abs(newMean) > MaxSafeFinite || !IsFinite(newM2) || newM2 > MaxSafeAccum {
			return fmt.Errorf("numeric_stats batch merge overflowed finite float range")
		}
		s.Mean = newMean
		s.MeanResidual = residual
		s.M2 = math.Max(newM2, 0.0)
		s.Count = nextCount
		s.StdDev = SampleStdDev(s.M2, s.Count)
		if batchMin < s.Min {
			s.Min = batchMin
		}
		if batchMax > s.Max {
			s.Max = batchMax
		}
	}
	if wasEmpty || tsMS >= s.LastTSMS {
		s.LastValue = batchLast
		s.LastTSMS = tsMS
	}
	return nil
}

// Merge implements FeatureState.Merge.
func (s *NumericStatsState) Merge(other FeatureState) error {
	if other == nil {
		return fmt.Errorf("%w: expected %s, got nil", ErrFeatureTypeMismatch, s.Type())
	}
	o, ok := other.(*NumericStatsState)
	if !ok {
		return fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, s.Type(), other.Type())
	}
	if o == nil {
		return fmt.Errorf("%w: expected %s, got nil", ErrFeatureTypeMismatch, s.Type())
	}
	return s.MergeNumeric(o)
}

// MergeNumeric algebraically merges other into s (Chan / Kish weighted merge).
func (s *NumericStatsState) MergeNumeric(other *NumericStatsState) error {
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
	if !floatPtrEqual(s.DecayHalfLifeSecs, other.DecayHalfLifeSecs) && (s.Count > 0 || s.DecayHalfLifeSecs != nil) {
		return fmt.Errorf("cannot merge numeric_stats states with different decay_half_life_secs")
	}
	effHL := s.DecayHalfLifeSecs
	if effHL == nil {
		effHL = other.DecayHalfLifeSecs
	}
	if effHL != nil {
		hl := *effHL
		if err := validateNumericDecayHalfLife(hl); err != nil {
			return err
		}
		if s.Count == 0 {
			cp := other.Clone().(*NumericStatsState)
			*s = *cp
			hlCopy := hl
			s.DecayHalfLifeSecs = &hlCopy
			if s.EffectiveWeight <= 0.0 {
				s.EffectiveWeight = float64(s.Count)
			}
			if s.EffectiveWeightSq <= 0.0 && s.EffectiveWeight > 0.0 {
				s.EffectiveWeightSq = s.resolvedWeightSq(s.EffectiveWeight)
			}
			refreshDerivedCaches(s)
			return nil
		}
		targetTS := s.LastTSMS
		if other.LastTSMS > targetTS {
			targetTS = other.LastTSMS
		}
		dtA := float64(SaturatingSubInt64(targetTS, s.LastTSMS)) / 1000.0
		dtB := float64(SaturatingSubInt64(targetTS, other.LastTSMS)) / 1000.0
		gA := math.Exp2(-ClampF64(dtA/hl, 0.0, 1000.0))
		gB := math.Exp2(-ClampF64(dtB/hl, 0.0, 1000.0))

		baseWA := s.EffectiveWeight
		if baseWA <= 0.0 {
			baseWA = float64(s.Count)
		}
		baseWB := other.EffectiveWeight
		if baseWB <= 0.0 {
			baseWB = float64(other.Count)
		}
		wA := baseWA * gA
		wB := baseWB * gB
		w2A := s.resolvedWeightSq(baseWA) * gA * gA
		w2B := other.resolvedWeightSq(baseWB) * gB * gB
		mA := s.M2 * gA
		mB := other.M2 * gB
		totalW := wA + wB
		totalW2 := w2A + w2B
		nextCount, ok := CheckedAddUint64(s.Count, other.Count)
		if !ok {
			return fmt.Errorf("numeric_stats merged count overflowed uint64")
		}
		if totalW > 0.0 {
			newMean, residual, delta := CombineMeans(s.Mean, s.MeanResidual, wA, other.Mean, other.MeanResidual, wB)
			rawM2, newStd, correction := MergeWeightedMoments(
				mA+mB,
				delta,
				wA, s.resolvedWeightCorrection(),
				wB, other.resolvedWeightCorrection(),
			)
			if !IsFinite(newMean) || math.Abs(newMean) > MaxSafeFinite ||
				!IsFinite(rawM2) || rawM2 < 0.0 || rawM2 > MaxSafeAccum ||
				!IsFinite(newStd) || newStd < 0.0 || newStd > MaxSafeStd ||
				!IsFinite(totalW) || totalW > MaxSafeFinite ||
				!IsFinite(totalW2) || totalW2 > MaxSafeAccum {
				return fmt.Errorf("numeric_stats decayed merge overflowed finite float range")
			}
			s.Mean = newMean
			s.MeanResidual = residual
			s.M2 = math.Max(rawM2, 0.0)
			s.StdDev = newStd
			s.EffectiveWeight = math.Max(totalW, MinPositiveF64)
			s.EffectiveWeightSq = ClampWeightSq(totalW2, s.EffectiveWeight)
			s.WeightCorrection = correction

			aMin := s.Min
			if gA < 1.0 {
				aMin = newMean - gA*math.Max(newMean-s.Min, 0.0)
			}
			aMax := s.Max
			if gA < 1.0 {
				aMax = newMean + gA*math.Max(s.Max-newMean, 0.0)
			}
			bMin := other.Min
			if gB < 1.0 {
				bMin = newMean - gB*math.Max(newMean-other.Min, 0.0)
			}
			bMax := other.Max
			if gB < 1.0 {
				bMax = newMean + gB*math.Max(other.Max-newMean, 0.0)
			}
			s.Min = math.Min(math.Min(aMin, bMin), newMean)
			s.Max = math.Max(math.Max(aMax, bMax), newMean)
		} else {
			s.EffectiveWeight = MinPositiveF64
			s.EffectiveWeightSq = 0.0
			s.WeightCorrection = 0.0
		}
		hlCopy := hl
		s.DecayHalfLifeSecs = &hlCopy
		s.Count = nextCount
		s.ClampedCount = SaturatingAddUint64(s.ClampedCount, other.ClampedCount)
		if other.LastTSMS >= s.LastTSMS {
			s.LastValue = other.LastValue
			s.LastTSMS = other.LastTSMS
		}
		return nil
	}

	if err := s.mergeBatch(other.Count, other.Mean, other.MeanResidual, other.M2, other.Min, other.Max, other.LastValue, other.LastTSMS); err != nil {
		return err
	}
	s.ClampedCount = SaturatingAddUint64(s.ClampedCount, other.ClampedCount)
	return nil
}

// Evaluate implements FeatureState.Evaluate.
func (s *NumericStatsState) Evaluate(feature string, obs Observation, _ int64, minSamples *uint64, dir ScoreDirection) (*FeatureEval, error) {
	if obs.Kind != ObsNumeric {
		return nil, fmt.Errorf("%w: numeric_stats expects numeric observation, got %s", ErrFeatureTypeMismatch, obs.Kind)
	}
	if dir == "" {
		dir = DirectionBoth
	}
	return s.EvaluateValue(feature, obs.Value, minSamples, dir)
}

// EvaluateValue scores a numeric value against the baseline distribution with directional support.
func (s *NumericStatsState) EvaluateValue(feature string, value float64, minSamples *uint64, dir ScoreDirection) (*FeatureEval, error) {
	if err := ValidateSafeF64("observation value", value); err != nil {
		return nil, err
	}
	if dir == "" {
		dir = DirectionBoth
	}
	var reasons []string
	exceedsMax := s.Count > 0 && value > s.Max
	belowMin := s.Count > 0 && value < s.Min

	residual := (value - s.Mean) - s.MeanResidual
	sd := s.ScoringStdDev()
	zScore := 0.0
	if s.Count >= 2 {
		zScore = StandardizedDeviation(residual, sd, 6.0)
	}

	var dirZ float64
	switch dir {
	case DirectionUpper:
		dirZ = math.Max(zScore, 0.0)
	case DirectionLower:
		dirZ = math.Max(-zScore, 0.0)
	default:
		dirZ = math.Abs(zScore)
	}
	checkUpper := dir == DirectionBoth || dir == DirectionUpper
	checkLower := dir == DirectionBoth || dir == DirectionLower

	var score float64
	if s.Count < 3 {
		if (checkUpper && exceedsMax) || (checkLower && belowMin) {
			score = 0.25
		} else {
			score = 0.0
		}
	} else if dirZ <= 0.0 {
		score = 0.0
	} else {
		score = 1.0 - math.Exp(-dirZ*dirZ/7.5)
	}

	if s.Count >= 3 && dirZ >= 3.0 {
		reasons = append(reasons, fmt.Sprintf("z_score_exceeds_3sigma (%.2f)", zScore))
	} else if s.Count >= 3 && dirZ >= 2.0 {
		reasons = append(reasons, fmt.Sprintf("z_score_elevated (%.2f)", zScore))
	}

	if s.Count >= 5 && checkUpper && exceedsMax {
		score = math.Max(score, 0.55)
		reasons = append(reasons, fmt.Sprintf("exceeds_historical_max (obs=%.2f, max=%.2f)", value, s.Max))
	} else if s.Count >= 5 && checkLower && belowMin {
		score = math.Max(score, 0.45)
		reasons = append(reasons, fmt.Sprintf("below_historical_min (obs=%.2f, min=%.2f)", value, s.Min))
	}

	anomalyScore := ClampF64(score, 0.0, 1.0)
	effWeight := float64(s.Count)
	var decayVal any
	if s.DecayHalfLifeSecs != nil {
		effWeight = s.EffectiveWeight
		decayVal = *s.DecayHalfLifeSecs
	}
	mat := MaturityFromSamples(s.Count, minSamples)
	status := "ok"
	if mat == MaturityCold {
		status = "cold"
	}
	return &FeatureEval{
		Feature:          feature,
		PrimitiveType:    PrimitiveNumericStats,
		Status:           status,
		Maturity:         mat,
		EffectiveSamples: s.Count,
		Score:            anomalyScore,
		Severity:         SeverityFromScore(anomalyScore),
		Reasons:          reasons,
		Unscorable:       s.Count < 3,
		InGate:           true,
		Metrics: map[string]any{
			"observed":             value,
			"z_score":              zScore,
			"mean":                 s.Mean,
			"std_dev":              sd,
			"min":                  s.Min,
			"max":                  s.Max,
			"sample_count":         s.Count,
			"clamped_count":        s.ClampedCount,
			"decay_half_life_secs": decayVal,
			"effective_weight":     effWeight,
			"exceeds_max":          exceedsMax,
			"below_min":            belowMin,
			"direction":            string(dir),
		},
	}, nil
}
