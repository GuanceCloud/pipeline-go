package modeling

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
)

const (
	DefaultPriorAlpha = 1.0
	DefaultPriorBeta  = 1.0
	MinPriorParam     = 1e-6
	MaxPriorParam     = 10000.0

	exactBBMaxTrials uint64 = 2000
	maxTailSteps     uint64 = 4096
)

// RateStatsState tracks Beta-Binomial success/trial baselines with optional exponential time decay,
// computing cancellation-free predictive tail probabilities (CE-14, CE-17, PRIM-19).
type RateStatsState struct {
	Successes         uint64   `json:"successes"`
	Trials            uint64   `json:"trials"`
	DecayedSuccesses  float64  `json:"decayed_successes,omitempty"`
	DecayedTrials     float64  `json:"decayed_trials,omitempty"`
	DecayedFailures   *float64 `json:"decayed_failures,omitempty"`
	PriorAlpha        float64  `json:"prior_alpha"`
	PriorBeta         float64  `json:"prior_beta"`
	DecayHalfLifeSecs *float64 `json:"decay_half_life_secs,omitempty"`
	LastTSMS          int64    `json:"last_ts_ms"`
	PosteriorMean     float64  `json:"posterior_mean"`
	EmpiricalRate     float64  `json:"empirical_rate"`
	PosteriorStd      float64  `json:"posterior_std"`
}

// UnmarshalJSON pre-fills default Beta(1, 1) priors when omitted in ModelKV JSON while preserving
// explicit values (including explicit 0, which Validate() subsequently rejects).
func (s *RateStatsState) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("rate_stats JSON must be an object")
	}
	type rateStatsAlias RateStatsState
	tmp := rateStatsAlias{
		PriorAlpha: DefaultPriorAlpha,
		PriorBeta:  DefaultPriorBeta,
	}
	if err := json.Unmarshal(trimmed, &tmp); err != nil {
		return err
	}
	*s = RateStatsState(tmp)
	return nil
}

// DefaultRateStatsState returns a Beta(1, 1) RateStatsState.
func DefaultRateStatsState() *RateStatsState {
	s := &RateStatsState{
		PriorAlpha: DefaultPriorAlpha,
		PriorBeta:  DefaultPriorBeta,
	}
	s.RefreshCached()
	return s
}

// NewRateStatsState constructs a validated RateStatsState.
func NewRateStatsState(priorAlpha, priorBeta, decayHalfLifeSecs *float64) (*RateStatsState, error) {
	a := DefaultPriorAlpha
	b := DefaultPriorBeta
	if priorAlpha != nil {
		a = *priorAlpha
	}
	if priorBeta != nil {
		b = *priorBeta
	}
	if err := validateRateParams(a, b, decayHalfLifeSecs); err != nil {
		return nil, err
	}
	var hlCopy *float64
	if decayHalfLifeSecs != nil {
		v := *decayHalfLifeSecs
		hlCopy = &v
	}
	s := &RateStatsState{
		PriorAlpha:        a,
		PriorBeta:         b,
		DecayHalfLifeSecs: hlCopy,
	}
	s.RefreshCached()
	return s, nil
}

func validateRateParams(priorAlpha, priorBeta float64, decayHalfLifeSecs *float64) error {
	if !IsFinite(priorAlpha) || priorAlpha < MinPriorParam || priorAlpha > MaxPriorParam ||
		!IsFinite(priorBeta) || priorBeta < MinPriorParam || priorBeta > MaxPriorParam {
		return fmt.Errorf("rate_stats prior_alpha and prior_beta must be finite and in [%g, %g]", MinPriorParam, MaxPriorParam)
	}
	if decayHalfLifeSecs != nil {
		hl := *decayHalfLifeSecs
		if !IsFinite(hl) || hl <= 0.0 || hl > float64(MaxTTLSecs) {
			return fmt.Errorf("rate_stats decay_half_life_secs must be finite and in (0, %d]", MaxTTLSecs)
		}
	}
	return nil
}

func rateDecayWeight(targetTS, eventTS int64, halfLifeSecs float64) float64 {
	elapsedSecs := float64(SaturatingSubInt64(targetTS, eventTS)) / 1000.0
	return math.Exp2(-ClampF64(elapsedSecs/halfLifeSecs, 0.0, 1000.0))
}

func ratePosteriorStd(alpha, beta float64) float64 {
	total := alpha + beta
	return (math.Sqrt(alpha) / math.Sqrt(total)) * (math.Sqrt(beta) / math.Sqrt(total)) / math.Sqrt(total+1.0)
}

func (s *RateStatsState) Type() PrimitiveType        { return PrimitiveRateStats }
func (s *RateStatsState) SampleCount() uint64        { return s.Trials }
func (s *RateStatsState) MinScorableSamples() uint64 { return 3 }
func (s *RateStatsState) IsScorable(_ int64) bool    { return s.Trials >= 3 }
func (s *RateStatsState) EstimatedBytes() int        { return 340 }

func (s *RateStatsState) Clone() FeatureState {
	if s == nil {
		return nil
	}
	cp := *s
	if s.DecayedFailures != nil {
		v := *s.DecayedFailures
		cp.DecayedFailures = &v
	}
	if s.DecayHalfLifeSecs != nil {
		v := *s.DecayHalfLifeSecs
		cp.DecayHalfLifeSecs = &v
	}
	return &cp
}

// EffectiveCounts returns (successes, trials) accounting for optional exponential decay.
func (s *RateStatsState) EffectiveCounts() (float64, float64) {
	if s.DecayHalfLifeSecs != nil && s.DecayedTrials > 0.0 {
		n := s.DecayedTrials
		k := ClampF64(s.DecayedSuccesses, 0.0, n)
		return k, n
	}
	return float64(s.Successes), float64(s.Trials)
}

func (s *RateStatsState) effectiveOutcomes() (float64, float64) {
	if s.DecayHalfLifeSecs != nil && s.DecayedTrials > 0.0 {
		succ, trials := s.EffectiveCounts()
		fail := trials - succ
		if s.DecayedFailures != nil {
			fail = *s.DecayedFailures
		}
		return succ, fail
	}
	return float64(s.Successes), float64(SaturatingSubUint64(s.Trials, s.Successes))
}

// PosteriorParams returns the Beta posterior parameters (alpha_post, beta_post).
func (s *RateStatsState) PosteriorParams() (float64, float64) {
	succ, fail := s.effectiveOutcomes()
	return s.PriorAlpha + succ, s.PriorBeta + fail
}

// RefreshCached recomputes PosteriorMean, PosteriorStd, and EmpiricalRate.
func (s *RateStatsState) RefreshCached() {
	if s.PriorAlpha == 0.0 && s.PriorBeta == 0.0 {
		s.PriorAlpha = DefaultPriorAlpha
		s.PriorBeta = DefaultPriorBeta
	}
	k, n := s.EffectiveCounts()
	a, b := s.PosteriorParams()
	s.PosteriorMean = a / (a + b)
	s.PosteriorStd = ratePosteriorStd(a, b)
	if n > 0.0 {
		s.EmpiricalRate = ClampF64(k/n, 0.0, 1.0)
	} else {
		s.EmpiricalRate = 0.0
	}
}

// Validate checks structural and numerical invariants on RateStatsState.
func (s *RateStatsState) Validate() error {
	if err := validateRateParams(s.PriorAlpha, s.PriorBeta, s.DecayHalfLifeSecs); err != nil {
		return err
	}
	if s.Successes > s.Trials {
		return fmt.Errorf("rate_stats successes cannot exceed trials")
	}
	if !IsFinite(s.DecayedSuccesses) || s.DecayedSuccesses < 0.0 || s.DecayedSuccesses > MaxSafeAccum ||
		!IsFinite(s.DecayedTrials) || s.DecayedTrials < 0.0 || s.DecayedTrials > MaxSafeAccum {
		return fmt.Errorf("rate_stats decayed counts must be finite and within safe bounds")
	}
	tol := 1e-6 * math.Max(s.DecayedTrials, 1.0)
	if s.DecayedSuccesses > s.DecayedTrials+tol {
		return fmt.Errorf("rate_stats decayed_successes cannot exceed decayed_trials")
	}
	if s.DecayedFailures != nil {
		f := *s.DecayedFailures
		if !IsFinite(f) || f < 0.0 || math.Abs(s.DecayedSuccesses+f-s.DecayedTrials) > tol {
			return fmt.Errorf("rate_stats decayed_outcomes do not sum to decayed_trials")
		}
	}
	if !IsFinite(s.PosteriorMean) || s.PosteriorMean < 0.0 || s.PosteriorMean > 1.0 ||
		!IsFinite(s.EmpiricalRate) || s.EmpiricalRate < 0.0 || s.EmpiricalRate > 1.0 ||
		!IsFinite(s.PosteriorStd) || s.PosteriorStd < 0.0 || s.PosteriorStd > 1.0 {
		return fmt.Errorf("rate_stats cached summary fields must be finite and in [0, 1]")
	}
	return nil
}

// Observe incorporates (successes, trials) at timestamp tsMS with optional priors and decay.
func (s *RateStatsState) Observe(successes, trials uint64, tsMS int64, priorAlpha, priorBeta, decayHalfLifeSecs *float64) error {
	if trials == 0 {
		return fmt.Errorf("observe_rate requires trials >= 1")
	}
	if successes > trials {
		return fmt.Errorf("observe_rate successes cannot exceed trials")
	}
	// Validate on a local snapshot so zero-value receivers are never mutated on error paths.
	base := *s
	if base.PriorAlpha == 0.0 && base.PriorBeta == 0.0 {
		base.PriorAlpha = DefaultPriorAlpha
		base.PriorBeta = DefaultPriorBeta
		base.RefreshCached()
	}
	if err := base.Validate(); err != nil {
		return err
	}
	effAlpha := base.PriorAlpha
	if priorAlpha != nil {
		effAlpha = *priorAlpha
	}
	effBeta := base.PriorBeta
	if priorBeta != nil {
		effBeta = *priorBeta
	}
	effHL := decayHalfLifeSecs
	if effHL == nil {
		effHL = base.DecayHalfLifeSecs
	}
	if err := validateRateParams(effAlpha, effBeta, effHL); err != nil {
		return err
	}
	if base.Trials > 0 && !floatPtrEqual(effHL, base.DecayHalfLifeSecs) {
		return fmt.Errorf("changing rate_stats decay_half_life_secs requires resetting the state")
	}

	nextTrials, ok := CheckedAddUint64(base.Trials, trials)
	if !ok {
		return fmt.Errorf("rate_stats trials overflowed uint64")
	}
	nextSuccesses, ok := CheckedAddUint64(base.Successes, successes)
	if !ok {
		return fmt.Errorf("rate_stats successes overflowed uint64")
	}
	nextLastTS := tsMS
	if base.Trials > 0 && base.LastTSMS > nextLastTS {
		nextLastTS = base.LastTSMS
	}

	var nextDecS, nextDecF float64
	if effHL != nil {
		hl := *effHL
		var oldS, oldF float64
		if base.Trials > 0 {
			oldS, oldF = base.effectiveOutcomes()
		}
		prevW := rateDecayWeight(nextLastTS, base.LastTSMS, hl)
		incW := rateDecayWeight(nextLastTS, tsMS, hl)
		nextDecS = oldS*prevW + float64(successes)*incW
		nextDecF = oldF*prevW + float64(trials-successes)*incW
	}
	nextDecN := nextDecS + nextDecF
	if !IsFinite(nextDecN) || nextDecN > MaxSafeAccum {
		return fmt.Errorf("rate_stats decayed counts overflowed safe finite bounds")
	}

	s.PriorAlpha = effAlpha
	s.PriorBeta = effBeta
	if effHL != nil {
		hlCopy := *effHL
		s.DecayHalfLifeSecs = &hlCopy
		fCopy := nextDecF
		s.DecayedFailures = &fCopy
	} else {
		s.DecayHalfLifeSecs = nil
		s.DecayedFailures = nil
	}
	s.Successes = nextSuccesses
	s.Trials = nextTrials
	s.DecayedSuccesses = nextDecS
	s.DecayedTrials = nextDecN
	s.LastTSMS = nextLastTS
	s.RefreshCached()
	return nil
}

// Merge implements FeatureState.Merge.
func (s *RateStatsState) Merge(other FeatureState) error {
	if other == nil {
		return fmt.Errorf("%w: expected %s, got nil", ErrFeatureTypeMismatch, s.Type())
	}
	o, ok := other.(*RateStatsState)
	if !ok {
		return fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, s.Type(), other.Type())
	}
	if o == nil {
		return fmt.Errorf("%w: expected %s, got nil", ErrFeatureTypeMismatch, s.Type())
	}
	return s.MergeRate(o)
}

// MergeRate algebraically merges other into s preserving empty-accumulator merge identity (CE-14).
func (s *RateStatsState) MergeRate(other *RateStatsState) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if other == nil {
		return nil
	}
	if err := other.Validate(); err != nil {
		return err
	}
	if other.Trials == 0 {
		return nil
	}
	if !floatPtrEqual(s.DecayHalfLifeSecs, other.DecayHalfLifeSecs) && (s.Trials != 0 || s.DecayHalfLifeSecs != nil) {
		return fmt.Errorf("cannot merge rate_stats states with different decay_half_life_secs")
	}
	if s.Trials == 0 {
		a := s.PriorAlpha
		b := s.PriorBeta
		cp := other.Clone().(*RateStatsState)
		*s = *cp
		if a != DefaultPriorAlpha || b != DefaultPriorBeta {
			s.PriorAlpha = a
			s.PriorBeta = b
		}
		s.RefreshCached()
		return nil
	}

	nextTrials, ok := CheckedAddUint64(s.Trials, other.Trials)
	if !ok {
		return fmt.Errorf("rate_stats merged trials overflowed uint64")
	}
	nextSuccesses, ok := CheckedAddUint64(s.Successes, other.Successes)
	if !ok {
		return fmt.Errorf("rate_stats merged successes overflowed uint64")
	}
	targetTS := s.LastTSMS
	if other.LastTSMS > targetTS {
		targetTS = other.LastTSMS
	}

	var nextDecS, nextDecF float64
	if s.DecayHalfLifeSecs != nil {
		hl := *s.DecayHalfLifeSecs
		sw := rateDecayWeight(targetTS, s.LastTSMS, hl)
		ow := rateDecayWeight(targetTS, other.LastTSMS, hl)
		sSucc, sFail := s.effectiveOutcomes()
		oSucc, oFail := other.effectiveOutcomes()
		nextDecS = sSucc*sw + oSucc*ow
		nextDecF = sFail*sw + oFail*ow
	}
	nextDecN := nextDecS + nextDecF
	if !IsFinite(nextDecN) || nextDecN > MaxSafeAccum {
		return fmt.Errorf("rate_stats decayed merge overflowed safe finite bounds")
	}

	s.Successes = nextSuccesses
	s.Trials = nextTrials
	s.DecayedSuccesses = nextDecS
	s.DecayedTrials = nextDecN
	if s.DecayHalfLifeSecs != nil {
		fCopy := nextDecF
		s.DecayedFailures = &fCopy
	} else {
		s.DecayedFailures = nil
	}
	s.LastTSMS = targetTS
	s.RefreshCached()
	return nil
}

// Evaluate implements FeatureState.Evaluate for both ObsRate and ObsNumeric proportion observations.
func (s *RateStatsState) Evaluate(feature string, obs Observation, _ int64, minSamples *uint64, dir ScoreDirection) (*FeatureEval, error) {
	if dir == "" {
		dir = DirectionBoth
	}
	switch obs.Kind {
	case ObsRate:
		return s.EvaluateCounts(feature, obs.Successes, obs.Trials, minSamples, dir)
	case ObsNumeric:
		return s.EvaluateProportion(feature, obs.Value, minSamples, dir)
	default:
		return nil, fmt.Errorf("%w: rate_stats expects rate or numeric observation, got %s", ErrFeatureTypeMismatch, obs.Kind)
	}
}

// EvaluateCounts computes exact/bounded Beta-Binomial predictive tail probabilities and anomaly score (CE-14, CE-17, PRIM-19).
func (s *RateStatsState) EvaluateCounts(feature string, obsSuccesses, obsTrials uint64, minSamples *uint64, dir ScoreDirection) (*FeatureEval, error) {
	if obsTrials == 0 {
		return nil, fmt.Errorf("rate_stats evaluation requires trials >= 1")
	}
	if obsSuccesses > obsTrials {
		return nil, fmt.Errorf("rate_stats evaluation successes cannot exceed trials")
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	if dir == "" {
		dir = DirectionBoth
	}

	obsRate := float64(obsSuccesses) / float64(obsTrials)
	aPost, bPost := s.PosteriorParams()
	nu := aPost + bPost
	pHat := aPost / nu
	pStd := ratePosteriorStd(aPost, bPost)
	trialsF := float64(obsTrials)
	sqrtNu := math.Sqrt(nu)
	predStd := math.Sqrt(trialsF) * (math.Sqrt(aPost) / sqrtNu) * (math.Sqrt(bPost) / sqrtNu) * math.Sqrt((nu+trialsF)/(nu+1.0))

	// Rare-side symmetry: orient so rare <= common to prevent probability-1 cancellation (CE-17).
	rareIsSuccess := aPost <= bPost
	var rareCount uint64
	var rare, common float64
	if rareIsSuccess {
		rareCount = obsSuccesses
		rare = aPost
		common = bPost
	} else {
		rareCount = obsTrials - obsSuccesses
		rare = bPost
		common = aPost
	}
	expectedRare := trialsF * (rare / nu)
	rareResidual := float64(rareCount) - expectedRare
	residual := rareResidual
	if !rareIsSuccess {
		residual = -rareResidual
	}
	predZ := 0.0
	if predStd > 0.0 && IsFinite(predStd) {
		predZ = ClampF64(residual/predStd, -1e6, 1e6)
	}

	mat := MaturityFromSamples(s.Trials, minSamples)
	if s.Trials < 3 {
		return &FeatureEval{
			Feature:          feature,
			PrimitiveType:    PrimitiveRateStats,
			Status:           "cold",
			Maturity:         mat,
			EffectiveSamples: s.Trials,
			Score:            0.0,
			Severity:         SeverityFromScore(0.0),
			Unscorable:       true,
			InGate:           true,
			Metrics: map[string]any{
				"observed_successes": obsSuccesses,
				"observed_trials":    obsTrials,
				"observed_rate":      obsRate,
				"posterior_mean":     pHat,
				"empirical_rate":     s.EmpiricalRate,
				"posterior_std":      pStd,
				"baseline_trials":    s.Trials,
				"baseline_successes": s.Successes,
				"predictive_z":       predZ,
				"direction":          string(dir),
			},
		}, nil
	}

	var up, low float64
	minEndpoint := rareCount
	if obsTrials-rareCount < minEndpoint {
		minEndpoint = obsTrials - rareCount
	}
	if rare == 1.0 {
		// Closed form for Beta(1, b): P(K >= k) = (n-k+1)_k / (b+n-k+1)_k.
		up = LogZeroProbability(rareCount, common, float64(obsTrials-rareCount)+1.0)
		if rareCount == obsTrials {
			low = 0.0
		} else {
			next := LogZeroProbability(rareCount+1, common, float64(obsTrials-rareCount))
			low = math.Log(-math.Expm1(next))
		}
	} else if obsTrials > exactBBMaxTrials && minEndpoint <= exactBBMaxTrials {
		if rareCount <= obsTrials-rareCount {
			up, low = sparseBetaBinomialLogTails(rareCount, obsTrials, rare, common)
		} else {
			l, u := sparseBetaBinomialLogTails(obsTrials-rareCount, obsTrials, common, rare)
			up, low = u, l
		}
	} else {
		var ok bool
		up, low, ok = boundedBetaBinomialLogTails(rareCount, obsTrials, rare, common)
		if !ok {
			zForRare := predZ
			if !rareIsSuccess {
				zForRare = -predZ
			}
			up, low = normalLogTails(zForRare)
		}
	}

	logPUpper, logPLower := up, low
	if !rareIsSuccess {
		logPUpper, logPLower = low, up
	}

	var logPEff float64
	switch dir {
	case DirectionUpper:
		logPEff = math.Min(logPUpper+math.Ln2, 0.0)
	case DirectionLower:
		logPEff = math.Min(logPLower+math.Ln2, 0.0)
	default:
		logPEff = math.Min(math.Min(logPUpper, logPLower)+math.Ln2, 0.0)
	}
	surprisal := 1e12
	if IsFinite(logPEff) {
		surprisal = ClampF64(-logPEff, 0.0, 1e12)
	}
	anomalyScore := ClampF64(1.0-math.Exp(-surprisal/4.0), 0.0, 1.0)

	var pTail float64
	switch dir {
	case DirectionUpper:
		pTail = ClampF64(math.Exp(logPUpper), 0.0, 1.0)
	case DirectionLower:
		pTail = ClampF64(math.Exp(logPLower), 0.0, 1.0)
	default:
		pTail = ClampF64(2.0*math.Exp(math.Min(logPUpper, logPLower)), 0.0, 1.0)
	}

	var reasons []string
	if anomalyScore >= 0.70 {
		reasons = append(reasons, fmt.Sprintf("rate_tail_spike (obs=%d/%d [%.1f%%], baseline=%.1f%%, p_tail=%.2e)",
			obsSuccesses, obsTrials, obsRate*100.0, pHat*100.0, pTail))
	} else if anomalyScore >= 0.45 {
		reasons = append(reasons, fmt.Sprintf("rate_tail_elevated (obs=%d/%d [%.1f%%], baseline=%.1f%%, p_tail=%.2e)",
			obsSuccesses, obsTrials, obsRate*100.0, pHat*100.0, pTail))
	}

	status := "ok"
	if mat == MaturityCold {
		status = "cold"
	}
	return &FeatureEval{
		Feature:          feature,
		PrimitiveType:    PrimitiveRateStats,
		Status:           status,
		Maturity:         mat,
		EffectiveSamples: s.Trials,
		Score:            anomalyScore,
		Severity:         SeverityFromScore(anomalyScore),
		Reasons:          reasons,
		Unscorable:       false,
		InGate:           true,
		Metrics: map[string]any{
			"observed_successes": obsSuccesses,
			"observed_trials":    obsTrials,
			"observed_rate":      obsRate,
			"posterior_mean":     pHat,
			"empirical_rate":     s.EmpiricalRate,
			"posterior_std":      pStd,
			"baseline_trials":    s.Trials,
			"baseline_successes": s.Successes,
			"predictive_z":       predZ,
			"tail_p_value":       pTail,
			"surprisal":          surprisal,
			"direction":          string(dir),
		},
	}, nil
}

// EvaluateProportion scores a raw proportion in [0.0, 1.0] against the Beta posterior.
func (s *RateStatsState) EvaluateProportion(feature string, observedRate float64, minSamples *uint64, dir ScoreDirection) (*FeatureEval, error) {
	if err := ValidateSafeF64("rate_stats observed rate", observedRate); err != nil {
		return nil, err
	}
	if observedRate < 0.0 || observedRate > 1.0 {
		return nil, fmt.Errorf("rate_stats numeric observation must be in [0.0, 1.0]")
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	if dir == "" {
		dir = DirectionBoth
	}
	a, b := s.PosteriorParams()
	pHat := a / (a + b)
	pStd := ratePosteriorStd(a, b)
	var residual float64
	if a <= b {
		residual = observedRate - pHat
	} else {
		residual = b/(a+b) - (1.0 - observedRate)
	}
	zScore := 0.0
	if s.Trials >= 3 {
		zScore = StandardizedDeviation(residual, pStd, 6.0)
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
	score := 0.0
	if s.Trials >= 3 && dirZ > 0.0 {
		score = ClampF64(1.0-math.Exp(-dirZ*dirZ/7.5), 0.0, 1.0)
	}
	var reasons []string
	if s.Trials >= 3 && dirZ >= 3.0 {
		reasons = append(reasons, fmt.Sprintf("rate_z_spike (obs=%.1f%%, baseline=%.1f%%, z=%.2f)", observedRate*100.0, pHat*100.0, zScore))
	} else if s.Trials >= 3 && dirZ >= 2.0 {
		reasons = append(reasons, fmt.Sprintf("rate_z_elevated (obs=%.1f%%, baseline=%.1f%%, z=%.2f)", observedRate*100.0, pHat*100.0, zScore))
	}
	mat := MaturityFromSamples(s.Trials, minSamples)
	status := "ok"
	if mat == MaturityCold {
		status = "cold"
	}
	return &FeatureEval{
		Feature:          feature,
		PrimitiveType:    PrimitiveRateStats,
		Status:           status,
		Maturity:         mat,
		EffectiveSamples: s.Trials,
		Score:            score,
		Severity:         SeverityFromScore(score),
		Reasons:          reasons,
		Unscorable:       s.Trials < 3,
		InGate:           true,
		Metrics: map[string]any{
			"observed_rate":      observedRate,
			"posterior_mean":     pHat,
			"empirical_rate":     s.EmpiricalRate,
			"posterior_std":      pStd,
			"baseline_trials":    s.Trials,
			"baseline_successes": s.Successes,
			"z_score":            zScore,
			"direction":          string(dir),
		},
	}, nil
}

func logBBPMF(k, n uint64, alpha, beta float64) float64 {
	zero := LogZeroProbability(n, alpha, beta)
	if k == 0 {
		return zero
	}
	count := float64(k)
	rem := float64(n - k)
	var rising float64
	if alpha <= count {
		rising = (alpha-1.0)*math.Log(count) + LogGammaRatioExcess(count, alpha) - LnGammaLanczos(alpha)
	} else {
		rising = count*math.Log(alpha) + LnPochhammerExcess(alpha, k) - LnGammaLanczos(count+1.0)
	}
	var falling float64
	if beta >= 1.0 {
		falling = LogZeroProbability(k, beta-1.0, rem+1.0)
	} else {
		falling = -LogZeroProbability(k, 1.0-beta, rem+beta)
	}
	return math.Min(zero+rising+falling, 0.0)
}

func logAddExp(a, b float64) float64 {
	if math.IsInf(a, -1) {
		return b
	}
	if math.IsInf(b, -1) {
		return a
	}
	hi := math.Max(a, b)
	lo := math.Min(a, b)
	return hi + math.Log1p(math.Exp(lo-hi))
}

func tailsFromSum(logMass, sum float64, upper bool) (float64, float64) {
	tail := math.Min(logMass+math.Log(sum), 0.0)
	other := math.Log(math.Min(math.Exp(logMass)-math.Expm1(tail), 1.0))
	if upper {
		return tail, other
	}
	return other, tail
}

func boundedBetaBinomialLogTails(k, n uint64, a, b float64) (float64, float64, bool) {
	if math.Min(a, float64(k)) > 1e6 {
		return 0, 0, false
	}
	logMass := logBBPMF(k, n, a, b)
	upper := float64(k) >= float64(n)*(a/(a+b))
	hasComplementEst := false
	var compUp, compLow float64

	if n > maxTailSteps && a+b < float64(n) {
		if upper && a >= 1.0 {
			if sum, ok := posteriorUpperTailSum(k, n, a, b); ok {
				u, l := tailsFromSum(logMass, sum, true)
				return u, l, true
			}
		}
		reflect := k > n-k
		for _, flipped := range [2]bool{reflect, !reflect} {
			var sum float64
			var ok bool
			if flipped {
				sum, ok = posteriorLowerTailSum(n-k, n, b, a)
			} else {
				sum, ok = posteriorLowerTailSum(k, n, a, b)
			}
			if ok {
				tu, tl := tailsFromSum(logMass, sum, flipped)
				complement := tu
				if flipped {
					complement = tl
				}
				if upper && !flipped && complement <= math.Log(1e-4) {
					if gsum, gok := groupedUpperTailSum(k, n, a, b); gok {
						u, l := tailsFromSum(logMass, gsum, true)
						return u, l, true
					}
					if complement > math.Log(1e-7) {
						hasComplementEst = true
						compUp, compLow = tu, tl
					}
					continue
				}
				if complement > math.Log(1e-12) {
					return tu, tl, true
				}
			}
		}
	}

	start := k
	pa, pb := a, b
	if !upper {
		start = n - k
		pa, pb = b, a
	}
	term := 1.0
	sum := 1.0
	for j := start; j < n; j++ {
		if j-start == maxTailSteps {
			if hasComplementEst {
				return compUp, compLow, true
			}
			return 0, 0, false
		}
		term *= float64(n-j) * (pa + float64(j)) / (float64(j+1) * (pb + float64(n-1-j)))
		sum += term
		if term < sum*5.75e-19 {
			break
		}
	}
	u, l := tailsFromSum(logMass, sum, upper)
	return u, l, true
}

func groupedUpperTailSum(k, n uint64, a, b float64) (float64, bool) {
	rem := float64(n - k)
	gap := ((b - 1.0) - (a-1.0)*(rem/float64(k+1))) / (rem + b - 1.0)
	if b <= 1.0 || gap <= 0.0 || gap >= 0.01 {
		return 0, false
	}
	step := uint64(math.Floor(0.08 / gap))
	if step > (n-k)/4 {
		return 0, false
	}
	h := float64(step)
	radius := 2.0 * h
	m2 := radius * (radius + 1.0) / (3.0 * h * h)
	m4 := m2 * (3.0*radius*(radius+1.0) - 1.0) / (5.0 * h * h)
	outer := (m4 - m2) / 24.0
	inner := (4.0*m2 - m4) / 6.0
	center := 1.0 - 2.0*(outer+inner)
	span := 4*step + 1
	sum := 0.0
	start := k
	for iter := uint64(0); iter < maxTailSteps/5; iter++ {
		if n-start < span {
			return 0, false
		}
		mass := func(i uint64) float64 {
			offset := start - k + i*step
			var rising float64
			if a >= 1.0 {
				rising = -LogZeroProbability(offset, a-1.0, float64(k)+1.0)
			} else {
				rising = LogZeroProbability(offset, 1.0-a, float64(k)+a)
			}
			return math.Exp(rising + LogZeroProbability(offset, b-1.0, float64(n-k-offset)+1.0))
		}
		block := outer*(mass(0)+mass(4)) + inner*(mass(1)+mass(3)) + center*mass(2)
		sum += block
		if block < sum*1e-15 {
			return sum * float64(span), true
		}
		start += span
	}
	return 0, false
}

func posteriorUpperTailSum(k, n uint64, a, b float64) (float64, bool) {
	kf := float64(k)
	nf := float64(n)
	term := kf / (kf + a - 1.0) * (float64(n-k) + b) / (a + b - 1.0)
	sum := term
	j := a - 1.0
	for iter := uint64(1); iter < maxTailSteps; iter++ {
		if j < 1.0 {
			break
		}
		term *= j / (b + j - 1.0) * ((nf + b + j) / (kf + j - 1.0))
		sum += term
		if term < sum*1e-17 {
			return sum, true
		}
		j -= 1.0
	}
	if j == 0.0 {
		return sum, true
	}
	return 0, false
}

func posteriorLowerTailSum(k, n uint64, a, b float64) (float64, bool) {
	kf := float64(k)
	nf := float64(n)
	term := float64(n-k) / (nf + a + b) * ((a + kf) / a)
	sum := term
	for i := uint64(0); i < maxTailSteps; i++ {
		alpha := a + float64(i)
		term *= (alpha + kf + 1.0) / (alpha + b + nf + 1.0) * ((alpha + b) / (alpha + 1.0))
		sum += term
		if !IsFinite(sum) {
			return 0, false
		}
		if term < sum*1e-17 {
			return sum, true
		}
	}
	return 0, false
}

func sparseBetaBinomialLogTails(k, n uint64, alpha, beta float64) (float64, float64) {
	const logTailTolerance = 38.0
	weight := LogZeroProbability(n, alpha, beta)
	before := math.Inf(-1)
	for j := uint64(0); j < k; j++ {
		before = logAddExp(before, weight)
		weight += math.Log((alpha+float64(j))/float64(j+1)) - math.Log1p((beta-1.0)/float64(n-j))
	}
	lower := math.Min(logAddExp(before, weight), 0.0)
	complement := math.Log(-math.Expm1(math.Min(before, 0.0)))
	if before < -1e-5 {
		return complement, lower
	}

	upper := weight
	limit := n
	if maxTailSteps < limit {
		limit = maxTailSteps
	}
	for j := k; j < limit; j++ {
		logCommonRatio := -math.Log1p((beta - 1.0) / float64(n-j))
		logRareRatio := math.Log(alpha+float64(j)) - math.Log(float64(j+1))
		logMaxRatio := logCommonRatio + math.Max(logRareRatio, 0.0)
		if logMaxRatio < 0.0 {
			logRemaining := weight + logMaxRatio - math.Log(-math.Expm1(logMaxRatio))
			if logRemaining < upper-logTailTolerance {
				return math.Min(upper, 0.0), lower
			}
		}
		weight += logCommonRatio + logRareRatio
		upper = logAddExp(upper, weight)
	}
	if n > maxTailSteps {
		upper = math.Max(upper, complement)
	}
	return math.Min(upper, 0.0), lower
}

func normalLogTails(z float64) (float64, float64) {
	absZ := 1e6
	if IsFinite(z) {
		absZ = math.Min(math.Abs(z), 1e6)
	}
	var logMinor float64
	if absZ <= 6.0 {
		erfc := ErfcAS(absZ / math.Sqrt2)
		logMinor = math.Log(math.Max(0.5*erfc, 1e-300))
	} else {
		logMinor = math.Max(
			-0.5*absZ*absZ-math.Log(absZ*math.Sqrt(2.0*math.Pi))+math.Log(math.Max(1.0-1.0/(absZ*absZ), 0.5)),
			-1e12,
		)
	}
	logMajor := math.Log(math.Max(1.0-math.Exp(logMinor), 1e-300))
	if z >= 0.0 {
		return logMinor, logMajor
	}
	return logMajor, logMinor
}
