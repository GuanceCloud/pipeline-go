package modeling

import (
	"fmt"
	"math"
)

// DefaultEMAHalfLifeSecs is the default continuous-time half-life for EmaState (1 hour).
const DefaultEMAHalfLifeSecs float64 = 3600.0

// EmaState tracks a continuous-time exponentially weighted moving average and variance
// with Knuth compensated mean residuals, capped mean/variance smoothing rates for idle-gap
// stability, late-event exponential age decay, and discrete smoothing for same-timestamp events.
type EmaState struct {
	Value        float64 `json:"value"`
	MeanResidual float64 `json:"mean_residual,omitempty"`
	Variance     float64 `json:"variance"`
	StdDev       float64 `json:"std_dev"`
	HalfLifeSecs float64 `json:"half_life_secs"`
	Observations uint64  `json:"observations"`
	LastTSMS     int64   `json:"last_ts_ms"`
}

func validateEMAHalfLife(hl float64) error {
	if !IsFinite(hl) || hl <= 0.0 || hl > float64(MaxTTLSecs) {
		return fmt.Errorf("ema half_life_secs must be finite and in (0, %d]", MaxTTLSecs)
	}
	return nil
}

// NewEmaState constructs a validated EmaState initialized with its first observation.
func NewEmaState(value, halfLifeSecs float64, tsMS int64) (*EmaState, error) {
	if err := ValidateSafeF64("value", value); err != nil {
		return nil, err
	}
	if err := validateEMAHalfLife(halfLifeSecs); err != nil {
		return nil, err
	}
	return &EmaState{
		Value:        value,
		MeanResidual: 0.0,
		Variance:     0.0,
		StdDev:       0.0,
		HalfLifeSecs: halfLifeSecs,
		Observations: 1,
		LastTSMS:     tsMS,
	}, nil
}

// NewEmptyEmaState constructs an empty validated EmaState with the given half-life.
func NewEmptyEmaState(halfLifeSecs float64) (*EmaState, error) {
	if err := validateEMAHalfLife(halfLifeSecs); err != nil {
		return nil, err
	}
	return &EmaState{
		HalfLifeSecs: halfLifeSecs,
	}, nil
}

func (s *EmaState) Type() PrimitiveType        { return PrimitiveEMA }
func (s *EmaState) SampleCount() uint64        { return s.Observations }
func (s *EmaState) MinScorableSamples() uint64 { return 3 }
func (s *EmaState) IsScorable(_ int64) bool    { return s.Observations >= 3 }
func (s *EmaState) EstimatedBytes() int        { return 260 }

func (s *EmaState) Clone() FeatureState {
	if s == nil {
		return nil
	}
	cp := *s
	return &cp
}

// Validate checks all structural and finite numeric invariants on EmaState.
func (s *EmaState) Validate() error {
	if err := ValidateSafeF64("ema.value", s.Value); err != nil {
		return err
	}
	if !ValidMeanResidual(s.Value, s.MeanResidual) {
		return fmt.Errorf("invalid ema mean residual")
	}
	if !IsFinite(s.Variance) || s.Variance < 0.0 || s.Variance > MaxSafeAccum ||
		!IsFinite(s.StdDev) || s.StdDev < 0.0 || s.StdDev > MaxSafeStd {
		return fmt.Errorf("ema variance/std_dev must be finite and within safe bounds")
	}
	if err := validateEMAHalfLife(s.HalfLifeSecs); err != nil {
		return err
	}
	return nil
}

// Update incorporates an observation into the continuous-time EMA & variance estimate.
func (s *EmaState) Update(value float64, halfLifeSecs *float64, tsMS int64) error {
	if err := ValidateSafeF64("value", value); err != nil {
		return err
	}
	effHL := s.HalfLifeSecs
	if halfLifeSecs != nil {
		if err := validateEMAHalfLife(*halfLifeSecs); err != nil {
			return err
		}
		effHL = *halfLifeSecs
	} else {
		if err := validateEMAHalfLife(effHL); err != nil {
			return err
		}
	}
	if s.Observations == 0 {
		s.HalfLifeSecs = effHL
		s.Value = value
		s.MeanResidual = 0.0
		s.Variance = 0.0
		s.StdDev = 0.0
		s.Observations = 1
		s.LastTSMS = tsMS
		return nil
	}
	if err := s.Validate(); err != nil {
		return err
	}

	var alpha float64
	if tsMS > s.LastTSMS {
		dtSecs := float64(SaturatingSubInt64(tsMS, s.LastTSMS)) / 1000.0
		// Cap mean alpha at 0.95 and variance alpha at 0.50 so long idle gaps smoothly
		// adapt the mean without collapsing variance to 0.0.
		alpha = math.Min(-math.Expm1(-dtSecs*math.Ln2/effHL), 0.95)
	} else if tsMS < s.LastTSMS {
		// Out-of-order late events decay exponentially by age relative to last_ts_ms so
		// delayed historical events cannot overwrite the current moving average.
		lateSecs := float64(SaturatingSubInt64(s.LastTSMS, tsMS)) / 1000.0
		denom := SaturatingAddUint64(s.Observations, 1)
		if denom > 20 {
			denom = 20
		}
		base := 1.0 / float64(denom)
		alpha = base * math.Exp2(-ClampF64(lateSecs/effHL, 0.0, 1000.0))
	} else {
		// Multiple observations at the exact same timestamp fall back to bounded discrete smoothing.
		denom := SaturatingAddUint64(s.Observations, 1)
		if denom > 20 {
			denom = 20
		}
		alpha = 1.0 / float64(denom)
	}
	varAlpha := math.Min(alpha, 0.5)

	newVal, newResidual, diff := CombineMeansFrac(s.Value, s.MeanResidual, value, 0.0, alpha)
	rawVar := (1.0 - varAlpha) * (s.Variance + varAlpha*diff*diff)
	newStd := math.Sqrt(math.Max(rawVar, 0.0))
	if !IsFinite(newVal) || math.Abs(newVal) > MaxSafeFinite ||
		!IsFinite(rawVar) || rawVar < 0.0 || rawVar > MaxSafeAccum ||
		!IsFinite(newStd) || newStd > MaxSafeStd {
		return fmt.Errorf("ema update overflowed safe finite float range")
	}

	s.HalfLifeSecs = effHL
	s.Value = newVal
	s.MeanResidual = newResidual
	s.Variance = math.Max(rawVar, 0.0)
	s.StdDev = newStd
	s.Observations = SaturatingAddUint64(s.Observations, 1)
	if tsMS > s.LastTSMS {
		s.LastTSMS = tsMS
	}
	return nil
}

// Merge implements FeatureState.Merge.
func (s *EmaState) Merge(other FeatureState) error {
	if other == nil {
		return fmt.Errorf("%w: expected %s, got nil", ErrFeatureTypeMismatch, s.Type())
	}
	o, ok := other.(*EmaState)
	if !ok {
		return fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, s.Type(), other.Type())
	}
	if o == nil {
		return fmt.Errorf("%w: expected %s, got nil", ErrFeatureTypeMismatch, s.Type())
	}
	return s.MergeEma(o)
}

// MergeEma algebraically merges another EmaState with matching half_life_secs into s.
func (s *EmaState) MergeEma(other *EmaState) error {
	if other == nil {
		return nil
	}
	if err := other.Validate(); err != nil {
		return err
	}
	if s.Observations == 0 {
		if s.HalfLifeSecs != 0 {
			if err := s.Validate(); err != nil {
				return err
			}
		}
		if other.Observations == 0 {
			return nil
		}
		*s = *other
		return nil
	}
	if err := s.Validate(); err != nil {
		return err
	}
	if other.Observations == 0 {
		return nil
	}
	if math.Abs(s.HalfLifeSecs-other.HalfLifeSecs) > 1e-9 {
		return fmt.Errorf("cannot merge ema states with different half_life_secs")
	}

	targetTS := s.LastTSMS
	if other.LastTSMS > targetTS {
		targetTS = other.LastTSMS
	}
	hl := s.HalfLifeSecs
	dtA := float64(SaturatingSubInt64(targetTS, s.LastTSMS)) / 1000.0
	dtB := float64(SaturatingSubInt64(targetTS, other.LastTSMS)) / 1000.0
	ga := math.Exp2(-ClampF64(dtA/hl, 0.0, 1000.0))
	gb := math.Exp2(-ClampF64(dtB/hl, 0.0, 1000.0))
	wa := float64(s.Observations) * ga
	wb := float64(other.Observations) * gb
	total := wa + wb
	// The newer state has decay factor 1 and a positive observation count.
	fracA := wa / total
	fracB := wb / total

	mergedMean, mergedResidual, delta := CombineMeans(
		s.Value, s.MeanResidual, wa,
		other.Value, other.MeanResidual, wb,
	)
	mergedVar := fracA*s.Variance + fracB*other.Variance + delta*delta*(fracA*fracB)
	mergedStd := math.Sqrt(math.Max(mergedVar, 0.0))
	if !IsFinite(mergedMean) || math.Abs(mergedMean) > MaxSafeFinite ||
		!IsFinite(mergedVar) || mergedVar < 0.0 || mergedVar > MaxSafeAccum ||
		!IsFinite(mergedStd) || mergedStd > MaxSafeStd {
		return fmt.Errorf("ema merge overflowed safe finite float range")
	}

	s.Value = mergedMean
	s.MeanResidual = mergedResidual
	s.Variance = math.Max(mergedVar, 0.0)
	s.StdDev = mergedStd
	s.Observations = SaturatingAddUint64(s.Observations, other.Observations)
	s.LastTSMS = targetTS
	return nil
}

// Evaluate implements FeatureState.Evaluate.
func (s *EmaState) Evaluate(feature string, obs Observation, evalTSMS int64, minSamples *uint64, dir ScoreDirection) (*FeatureEval, error) {
	if obs.Kind != ObsNumeric {
		return nil, fmt.Errorf("%w: ema expects numeric observation, got %s", ErrFeatureTypeMismatch, obs.Kind)
	}
	if dir == "" {
		dir = DirectionBoth
	}
	return s.EvaluateWithDirection(feature, obs.Value, evalTSMS, minSamples, dir)
}

// EvaluateValue scores value against the EMA baseline using DirectionBoth.
func (s *EmaState) EvaluateValue(feature string, value float64, evalTSMS int64, minSamples *uint64) (*FeatureEval, error) {
	return s.EvaluateWithDirection(feature, value, evalTSMS, minSamples, DirectionBoth)
}

// EvaluateWithDirection scores a numeric observation against the EMA baseline with directional support.
func (s *EmaState) EvaluateWithDirection(feature string, value float64, evalTSMS int64, minSamples *uint64, dir ScoreDirection) (*FeatureEval, error) {
	if err := ValidateSafeF64("observation value", value); err != nil {
		return nil, err
	}
	if dir == "" {
		dir = DirectionBoth
	}

	delta := (value - s.Value) - s.MeanResidual
	zScore := 0.0
	if s.Observations >= 2 {
		zScore = StandardizedDeviation(delta, s.StdDev, 5.0)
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

	var reasons []string
	anomalyScore := 0.0
	if s.Observations >= 3 && dirZ > 0.0 {
		anomalyScore = ClampF64(1.0-math.Exp(-dirZ*dirZ/7.5), 0.0, 1.0)
	}
	if s.Observations >= 3 && dirZ >= 3.0 {
		reasons = append(reasons, fmt.Sprintf("ema_z_score_spike (%.2f)", zScore))
	} else if s.Observations >= 3 && dirZ >= 2.0 {
		reasons = append(reasons, fmt.Sprintf("ema_z_score_elevated (%.2f)", zScore))
	}

	ageMS := SaturatingSubInt64(evalTSMS, s.LastTSMS)
	if ageMS < 0 {
		ageMS = 0
	}
	ageSecs := float64(ageMS) / 1000.0

	mat := MaturityFromSamples(s.Observations, minSamples)
	status := "ok"
	if mat == MaturityCold {
		status = "cold"
	}
	return &FeatureEval{
		Feature:          feature,
		PrimitiveType:    PrimitiveEMA,
		Status:           status,
		Maturity:         mat,
		EffectiveSamples: s.Observations,
		Score:            anomalyScore,
		Severity:         SeverityFromScore(anomalyScore),
		Reasons:          reasons,
		Unscorable:       s.Observations < 3,
		InGate:           true,
		Metrics: map[string]any{
			"observed":       value,
			"ema_value":      s.Value,
			"ema_std_dev":    s.StdDev,
			"ema_z_score":    zScore,
			"half_life_secs": s.HalfLifeSecs,
			"observations":   s.Observations,
			"staleness_secs": ageSecs,
			"direction":      string(dir),
		},
	}, nil
}
