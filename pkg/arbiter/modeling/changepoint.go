package modeling

import (
	"fmt"
	"math"
)

const (
	DefaultCusumDriftK     = 0.5
	DefaultCusumThresholdH = 5.0
)

// ChangePointState implements bidirectional CUSUM mean-shift detection with shared
// read-only ProjectCusum projection so Evaluate and Observe agree identically (PRIM-15).
type ChangePointState struct {
	Count                uint64  `json:"count"`
	Mean                 float64 `json:"mean"`
	MeanResidual         float64 `json:"mean_residual,omitempty"`
	M2                   float64 `json:"m2"`
	StdDev               float64 `json:"std_dev"`
	CusumPos             float64 `json:"cusum_pos"`
	CusumNeg             float64 `json:"cusum_neg"`
	DriftK               float64 `json:"drift_k"`
	ThresholdH           float64 `json:"threshold_h"`
	AutoReset            bool    `json:"auto_reset"`
	ChangePointsDetected uint64  `json:"change_points_detected"`
	LastChangeTSMS       *int64  `json:"last_change_ts_ms,omitempty"`
	LastValue            float64 `json:"last_value"`
	LastTSMS             int64   `json:"last_ts_ms"`
}

// NewChangePointState creates a validated ChangePointState.
func NewChangePointState(driftK, thresholdH float64, autoReset bool) (*ChangePointState, error) {
	if err := validateCusumParams(driftK, thresholdH); err != nil {
		return nil, err
	}
	return &ChangePointState{
		DriftK:     driftK,
		ThresholdH: thresholdH,
		AutoReset:  autoReset,
	}, nil
}

func validateCusumParams(driftK, thresholdH float64) error {
	if !IsFinite(driftK) || driftK <= 0.0 || driftK > 10.0 {
		return fmt.Errorf("change_point drift_k must be in (0, 10]")
	}
	if !IsFinite(thresholdH) || thresholdH <= 0.5 || thresholdH > 100.0 {
		return fmt.Errorf("change_point threshold_h must be in (0.5, 100]")
	}
	return nil
}

func (s *ChangePointState) Type() PrimitiveType        { return PrimitiveChangePoint }
func (s *ChangePointState) SampleCount() uint64        { return s.Count }
func (s *ChangePointState) MinScorableSamples() uint64 { return 5 }
func (s *ChangePointState) IsScorable(_ int64) bool    { return s.Count >= 5 }
func (s *ChangePointState) EstimatedBytes() int        { return 364 }

func (s *ChangePointState) Clone() FeatureState {
	if s == nil {
		return nil
	}
	cp := *s
	if s.LastChangeTSMS != nil {
		v := *s.LastChangeTSMS
		cp.LastChangeTSMS = &v
	}
	return &cp
}

// ScoringStdDev recovers dispersion from subnormal M2 caches (PRIM-01).
func (s *ChangePointState) ScoringStdDev() float64 {
	return RecoverSampleStdDev(s.StdDev, s.M2, s.Count)
}

// ProjectCusum computes the read-only projected (cusum_pos, cusum_neg, z_score) for value
// clamping z to [-6, 6] and CUSUM accumulators to [0, max(2*h, h+6)] (PRIM-15).
func (s *ChangePointState) ProjectCusum(value, driftK, thresholdH float64) (pos, neg, z float64) {
	if s.Count < 5 {
		return 0.0, 0.0, 0.0
	}
	capVal := math.Max(2.0*thresholdH, thresholdH+6.0)
	residual := (value - s.Mean) - s.MeanResidual
	z = ClampF64(StandardizedDeviation(residual, s.ScoringStdDev(), 4.0), -6.0, 6.0)
	pos = ClampF64(math.Min(s.CusumPos, capVal)+z-driftK, 0.0, capVal)
	neg = ClampF64(math.Min(s.CusumNeg, capVal)-z-driftK, 0.0, capVal)
	return pos, neg, z
}

// Validate checks structural and numerical bounds on ChangePointState.
func (s *ChangePointState) Validate() error {
	if err := validateCusumParams(s.DriftK, s.ThresholdH); err != nil {
		return err
	}
	if err := ValidateSafeF64("change_point.mean", s.Mean); err != nil {
		return err
	}
	if err := ValidateSafeF64("change_point.last_value", s.LastValue); err != nil {
		return err
	}
	if !ValidMeanResidual(s.Mean, s.MeanResidual) {
		return fmt.Errorf("invalid change_point mean residual")
	}
	cusumCap := math.Max(2.0*s.ThresholdH, s.ThresholdH+6.0)
	if !IsFinite(s.M2) || s.M2 < 0.0 || s.M2 > MaxSafeAccum ||
		!IsFinite(s.StdDev) || s.StdDev < 0.0 || s.StdDev > MaxSafeStd ||
		!IsFinite(s.CusumPos) || s.CusumPos < 0.0 || s.CusumPos > cusumCap*(1.0+1e-6) ||
		!IsFinite(s.CusumNeg) || s.CusumNeg < 0.0 || s.CusumNeg > cusumCap*(1.0+1e-6) {
		return fmt.Errorf("change_point variance/cusum fields must be finite and within safe bounds")
	}
	if s.Count <= 1 && s.M2 > 0.0 {
		return fmt.Errorf("change_point m2 must be 0 when count <= 1")
	}
	return nil
}

// Observe advances the CUSUM detector and running reference distribution, returning whether a changepoint triggered.
func (s *ChangePointState) Observe(value float64, tsMS int64, driftK, thresholdH *float64, autoReset *bool) (bool, error) {
	if err := ValidateSafeF64("changepoint observation value", value); err != nil {
		return false, err
	}
	dk := s.DriftK
	if driftK != nil {
		dk = *driftK
	}
	th := s.ThresholdH
	if thresholdH != nil {
		th = *thresholdH
	}
	ar := s.AutoReset
	if autoReset != nil {
		ar = *autoReset
	}
	if err := validateCusumParams(dk, th); err != nil {
		return false, err
	}

	nextPos, nextNeg, _ := s.ProjectCusum(value, dk, th)
	posCrossed := nextPos >= th && (ar || s.CusumPos < th)
	negCrossed := nextNeg >= th && (ar || s.CusumNeg < th)
	triggered := posCrossed || negCrossed

	var nextCount uint64
	var newMean, meanResidual, newM2, newStd float64
	if s.Count == 0 {
		nextCount = 1
		newMean = value
	} else {
		var ok bool
		nextCount, ok = CheckedAddUint64(s.Count, 1)
		if !ok {
			return false, fmt.Errorf("change_point sample count overflowed uint64")
		}
		var delta float64
		newMean, meanResidual, delta = CombineMeansFrac(s.Mean, s.MeanResidual, value, 0.0, 1.0/float64(nextCount))
		newM2 = s.M2 + delta*delta*(float64(s.Count)/float64(nextCount))
		newStd = SampleStdDev(newM2, nextCount)
		if !IsFinite(newMean) || math.Abs(newMean) > MaxSafeFinite ||
			!IsFinite(newM2) || newM2 > MaxSafeAccum ||
			!IsFinite(newStd) || newStd > MaxSafeStd {
			return false, fmt.Errorf("change_point observation overflowed safe finite float range")
		}
		newM2 = math.Max(newM2, 0.0)
	}

	wasEmpty := s.Count == 0
	s.DriftK = dk
	s.ThresholdH = th
	s.AutoReset = ar
	s.Count = nextCount
	s.Mean = newMean
	s.MeanResidual = meanResidual
	s.M2 = newM2
	s.StdDev = newStd
	if triggered {
		s.ChangePointsDetected = SaturatingAddUint64(s.ChangePointsDetected, 1)
		ts := tsMS
		if s.LastChangeTSMS != nil && *s.LastChangeTSMS > ts {
			ts = *s.LastChangeTSMS
		}
		s.LastChangeTSMS = &ts
		if s.AutoReset {
			s.CusumPos = 0.0
			s.CusumNeg = 0.0
		} else {
			s.CusumPos = nextPos
			s.CusumNeg = nextNeg
		}
	} else {
		s.CusumPos = nextPos
		s.CusumNeg = nextNeg
	}
	if wasEmpty || tsMS >= s.LastTSMS {
		s.LastValue = value
		s.LastTSMS = tsMS
	}
	return triggered, nil
}

// Merge implements FeatureState.Merge.
func (s *ChangePointState) Merge(other FeatureState) error {
	if other == nil {
		return fmt.Errorf("%w: expected %s, got nil", ErrFeatureTypeMismatch, s.Type())
	}
	o, ok := other.(*ChangePointState)
	if !ok {
		return fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, s.Type(), other.Type())
	}
	if o == nil {
		return fmt.Errorf("%w: expected %s, got nil", ErrFeatureTypeMismatch, s.Type())
	}
	return s.MergeChangePoint(o)
}

// MergeChangePoint algebraically merges other into s, rescaling incoming CUSUM pressure to s.ThresholdH.
func (s *ChangePointState) MergeChangePoint(other *ChangePointState) error {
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
	if s.Count == 0 {
		cp := other.Clone().(*ChangePointState)
		*s = *cp
		s.StdDev = SampleStdDev(s.M2, s.Count)
		return nil
	}
	if math.Abs(s.DriftK-other.DriftK) > 1e-12 || s.AutoReset != other.AutoReset {
		return fmt.Errorf("cannot merge change_point states with different drift_k or auto_reset")
	}
	na := float64(s.Count)
	nb := float64(other.Count)
	total := na + nb
	newMean, residual, delta := CombineMeans(s.Mean, s.MeanResidual, na, other.Mean, other.MeanResidual, nb)
	newM2 := s.M2 + other.M2 + delta*delta*(na*nb/total)
	if !IsFinite(newMean) || math.Abs(newMean) > MaxSafeFinite || !IsFinite(newM2) || newM2 > MaxSafeAccum {
		return fmt.Errorf("change_point merge overflowed safe finite float range")
	}
	newCount, ok := CheckedAddUint64(s.Count, other.Count)
	if !ok {
		return fmt.Errorf("change_point merged count overflowed uint64")
	}
	newStd := SampleStdDev(newM2, newCount)
	if !IsFinite(newStd) || newStd > MaxSafeStd {
		return fmt.Errorf("change_point merged std_dev overflowed safe range")
	}
	cusumCap := math.Max(2.0*s.ThresholdH, s.ThresholdH+6.0)
	scale := s.ThresholdH / math.Max(other.ThresholdH, 1e-6)
	scaledPos := ClampF64(other.CusumPos*scale, 0.0, cusumCap)
	scaledNeg := ClampF64(other.CusumNeg*scale, 0.0, cusumCap)

	s.Mean = newMean
	s.MeanResidual = residual
	s.M2 = math.Max(newM2, 0.0)
	s.Count = newCount
	s.StdDev = newStd
	s.CusumPos = math.Min(math.Max(s.CusumPos, scaledPos), cusumCap)
	s.CusumNeg = math.Min(math.Max(s.CusumNeg, scaledNeg), cusumCap)
	s.ChangePointsDetected = SaturatingAddUint64(s.ChangePointsDetected, other.ChangePointsDetected)
	if other.LastChangeTSMS != nil {
		ts := *other.LastChangeTSMS
		if s.LastChangeTSMS == nil || ts > *s.LastChangeTSMS {
			s.LastChangeTSMS = &ts
		}
	}
	if other.LastTSMS >= s.LastTSMS {
		s.LastTSMS = other.LastTSMS
		s.LastValue = other.LastValue
	}
	return nil
}

// Evaluate implements FeatureState.Evaluate (read-only projection).
func (s *ChangePointState) Evaluate(feature string, obs Observation, _ int64, minSamples *uint64, dir ScoreDirection) (*FeatureEval, error) {
	if obs.Kind != ObsNumeric {
		return nil, fmt.Errorf("%w: change_point expects numeric observation, got %s", ErrFeatureTypeMismatch, obs.Kind)
	}
	if dir == "" {
		dir = DirectionBoth
	}
	return s.EvaluateValue(feature, obs.Value, minSamples, dir)
}

// EvaluateValue scores a numeric value using read-only ProjectCusum (PRIM-15).
func (s *ChangePointState) EvaluateValue(feature string, value float64, minSamples *uint64, dir ScoreDirection) (*FeatureEval, error) {
	if err := ValidateSafeF64("changepoint evaluation value", value); err != nil {
		return nil, err
	}
	if dir == "" {
		dir = DirectionBoth
	}
	mat := MaturityFromSamples(s.Count, minSamples)
	projPos, projNeg, z := s.ProjectCusum(value, s.DriftK, s.ThresholdH)
	var projActive float64
	var dirLabel string
	switch dir {
	case DirectionUpper:
		projActive = projPos
		dirLabel = "upward"
	case DirectionLower:
		projActive = projNeg
		dirLabel = "downward"
	default:
		if projPos >= projNeg {
			projActive = projPos
			dirLabel = "upward"
		} else {
			projActive = projNeg
			dirLabel = "downward"
		}
	}
	ratio := projActive / math.Max(s.ThresholdH, 1e-6)

	var reasons []string
	var anomalyScore float64
	if s.Count < 5 {
		anomalyScore = 0.0
	} else if projActive >= s.ThresholdH {
		reasons = append(reasons, fmt.Sprintf("cusum_%s_changepoint (cusum=%.2f >= h=%.2f, z=%.2f)", dirLabel, projActive, s.ThresholdH, z))
		anomalyScore = math.Min(0.84+0.14*math.Min(ratio-1.0, 1.0), 0.98)
	} else if ratio >= 0.6 {
		reasons = append(reasons, fmt.Sprintf("cusum_drift_accumulating (cusum=%.2f/%.2f)", projActive, s.ThresholdH))
		anomalyScore = 0.45 + (ratio-0.6)*0.85
	} else {
		anomalyScore = ClampF64(ratio*0.45, 0.0, 0.45)
	}
	anomalyScore = ClampF64(anomalyScore, 0.0, 1.0)
	status := "ok"
	if mat == MaturityCold {
		status = "cold"
	}
	var lastChangeVal any
	if s.LastChangeTSMS != nil {
		lastChangeVal = *s.LastChangeTSMS
	}
	return &FeatureEval{
		Feature:          feature,
		PrimitiveType:    PrimitiveChangePoint,
		Status:           status,
		Maturity:         mat,
		EffectiveSamples: s.Count,
		Score:            anomalyScore,
		Severity:         SeverityFromScore(anomalyScore),
		Reasons:          reasons,
		Unscorable:       s.Count < 5,
		InGate:           true,
		Metrics: map[string]any{
			"observed":               value,
			"mean":                   s.Mean,
			"std_dev":                s.ScoringStdDev(),
			"z_score":                z,
			"cusum_pos":              s.CusumPos,
			"cusum_neg":              s.CusumNeg,
			"projected_cusum_max":    projActive,
			"threshold_h":            s.ThresholdH,
			"cusum_ratio":            ratio,
			"change_points_detected": s.ChangePointsDetected,
			"last_change_ts_ms":      lastChangeVal,
			"direction":              string(dir),
		},
	}, nil
}
