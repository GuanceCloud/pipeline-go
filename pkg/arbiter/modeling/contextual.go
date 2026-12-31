package modeling

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"math/bits"
	"sort"
	"strings"
)

const (
	DefaultMaxContexts = 16
	MinMaxContexts     = 2
	MaxAllowedContexts = 64
	MaxContextKeyLen   = 128
)

// ContextualNumericState tracks conditional numeric distributions keyed by discrete context
// labels (e.g. "corp" vs "vpn") alongside a global fallback NumericStatsState, with atomic
// update-before-eviction, exact log2 decayed-mass eviction (CE-22), and unseen-context novelty.
type ContextualNumericState struct {
	MaxContexts       int                           `json:"max_contexts"`
	ClampSigma        *float64                      `json:"clamp_sigma,omitempty"`
	DecayHalfLifeSecs *float64                      `json:"decay_half_life_secs,omitempty"`
	TotalCount        uint64                        `json:"total_count"`
	EvictedContexts   uint64                        `json:"evicted_contexts"`
	Global            NumericStatsState             `json:"global"`
	Contexts          map[string]*NumericStatsState `json:"contexts"`
}

type contextualNumericWire struct {
	MaxContexts       int                           `json:"max_contexts"`
	ClampSigma        *float64                      `json:"clamp_sigma,omitempty"`
	DecayHalfLifeSecs *float64                      `json:"decay_half_life_secs,omitempty"`
	TotalCount        uint64                        `json:"total_count"`
	EvictedContexts   uint64                        `json:"evicted_contexts"`
	Global            NumericStatsState             `json:"global"`
	Contexts          map[string]*NumericStatsState `json:"contexts"`
}

// MarshalJSON guarantees Contexts serializes as {} instead of null when empty.
func (s ContextualNumericState) MarshalJSON() ([]byte, error) {
	wire := contextualNumericWire(s)
	if wire.Contexts == nil {
		wire.Contexts = make(map[string]*NumericStatsState)
	}
	return json.Marshal(wire)
}

// UnmarshalJSON decodes a ContextualNumericState JSON object with a non-nil Contexts map.
func (s *ContextualNumericState) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("contextual_numeric JSON must be an object")
	}
	var wire contextualNumericWire
	if err := json.Unmarshal(trimmed, &wire); err != nil {
		return err
	}
	if wire.Contexts == nil {
		wire.Contexts = make(map[string]*NumericStatsState)
	}
	*s = ContextualNumericState(wire)
	return nil
}

func validateContextualParams(maxContexts int, clampSigma, decayHalfLifeSecs *float64) error {
	if maxContexts < MinMaxContexts || maxContexts > MaxAllowedContexts {
		return fmt.Errorf("contextual_numeric max_contexts must be in %d..=%d", MinMaxContexts, MaxAllowedContexts)
	}
	if clampSigma != nil {
		k := *clampSigma
		if !IsFinite(k) || k < 1.0 {
			return fmt.Errorf("contextual_numeric clamp_sigma must be finite and >= 1.0")
		}
	}
	if decayHalfLifeSecs != nil {
		hl := *decayHalfLifeSecs
		if !IsFinite(hl) || hl <= 0.0 || hl > float64(MaxTTLSecs) {
			return fmt.Errorf("contextual_numeric decay_half_life_secs must be finite and in (0, %d]", MaxTTLSecs)
		}
	}
	return nil
}

func validateNestedNumeric(prefix, ctxName string, s *NumericStatsState, expectedDecay *float64) error {
	label := prefix
	if ctxName != "" {
		label = prefix + "." + ctxName
	}
	if s == nil {
		return fmt.Errorf("%s: nil numeric stats state", label)
	}
	if err := s.Validate(); err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	if (s.Count > 0 || s.DecayHalfLifeSecs != nil) && !floatPtrEqual(s.DecayHalfLifeSecs, expectedDecay) {
		return fmt.Errorf("%s: decay_half_life_secs must match parent contextual_numeric", label)
	}
	return nil
}

// NewContextualNumericState constructs a validated ContextualNumericState.
func NewContextualNumericState(maxContexts int, clampSigma, decayHalfLifeSecs *float64) (*ContextualNumericState, error) {
	if err := validateContextualParams(maxContexts, clampSigma, decayHalfLifeSecs); err != nil {
		return nil, err
	}
	var csCopy, hlCopy, globalHL *float64
	if clampSigma != nil {
		v := *clampSigma
		csCopy = &v
	}
	if decayHalfLifeSecs != nil {
		v := *decayHalfLifeSecs
		hlCopy = &v
		v2 := *decayHalfLifeSecs
		globalHL = &v2
	}
	return &ContextualNumericState{
		MaxContexts:       maxContexts,
		ClampSigma:        csCopy,
		DecayHalfLifeSecs: hlCopy,
		TotalCount:        0,
		EvictedContexts:   0,
		Global: NumericStatsState{
			DecayHalfLifeSecs: globalHL,
		},
		Contexts: make(map[string]*NumericStatsState),
	}, nil
}

func (s *ContextualNumericState) Type() PrimitiveType        { return PrimitiveContextualNumeric }
func (s *ContextualNumericState) SampleCount() uint64        { return s.TotalCount }
func (s *ContextualNumericState) MinScorableSamples() uint64 { return 3 }
func (s *ContextualNumericState) IsScorable(_ int64) bool    { return s.Global.Count >= 3 }

// IsScorableForContext reports whether the specific context sub-baseline has at least 3 samples.
func (s *ContextualNumericState) IsScorableForContext(context string) bool {
	if st, ok := s.Contexts[context]; ok && st != nil {
		return st.Count >= 3
	}
	return false
}

// EstimatedBytes returns the serialized JSON size estimate accounting for key escaping.
func (s *ContextualNumericState) EstimatedBytes() int {
	total := 512
	for k := range s.Contexts {
		total += jsonEscapedStrLen(k) + 400
	}
	return total
}

func (s *ContextualNumericState) Clone() FeatureState {
	if s == nil {
		return nil
	}
	cp := ContextualNumericState{
		MaxContexts:     s.MaxContexts,
		TotalCount:      s.TotalCount,
		EvictedContexts: s.EvictedContexts,
		Global:          *(s.Global.Clone().(*NumericStatsState)),
		Contexts:        make(map[string]*NumericStatsState, len(s.Contexts)),
	}
	if s.ClampSigma != nil {
		v := *s.ClampSigma
		cp.ClampSigma = &v
	}
	if s.DecayHalfLifeSecs != nil {
		v := *s.DecayHalfLifeSecs
		cp.DecayHalfLifeSecs = &v
	}
	for k, st := range s.Contexts {
		if st != nil {
			cp.Contexts[k] = st.Clone().(*NumericStatsState)
		}
	}
	return &cp
}

// Validate checks all parameter bounds, global/context numeric invariants, and 128-bit count sums.
func (s *ContextualNumericState) Validate() error {
	if err := validateContextualParams(s.MaxContexts, s.ClampSigma, s.DecayHalfLifeSecs); err != nil {
		return err
	}
	if len(s.Contexts) > s.MaxContexts {
		return fmt.Errorf("contextual_numeric contexts count exceeds max_contexts")
	}
	if err := validateNestedNumeric("contextual_numeric.global", "", &s.Global, s.DecayHalfLifeSecs); err != nil {
		return err
	}
	if s.Global.Count != s.TotalCount {
		return fmt.Errorf("contextual_numeric global.count must equal total_count")
	}
	var sumLo, sumHi uint64
	for ctx, st := range s.Contexts {
		if len(ctx) == 0 || len(ctx) > MaxContextKeyLen {
			return fmt.Errorf("contextual_numeric context key length must be in 1..=%d", MaxContextKeyLen)
		}
		if err := validateNestedNumeric("contextual_numeric.contexts", ctx, st, s.DecayHalfLifeSecs); err != nil {
			return err
		}
		var carry uint64
		sumLo, carry = bits.Add64(sumLo, st.Count, 0)
		sumHi += carry
	}
	if sumHi > 0 || sumLo > s.TotalCount {
		return fmt.Errorf("contextual_numeric sum of context counts cannot exceed total_count")
	}
	return nil
}

func contextDecayedMass(st *NumericStatsState, refTSMS int64, halfLifeSecs float64) float64 {
	baseW := st.EffectiveWeight
	if baseW <= 0.0 {
		baseW = float64(st.Count)
	}
	dtMS := SaturatingSubInt64(refTSMS, st.LastTSMS)
	if dtMS < 0 {
		dtMS = 0
	}
	dtSecs := float64(dtMS) / 1000.0
	return baseW * math.Exp2(-(dtSecs / halfLifeSecs))
}

// contextDecayedLog2Mass computes exact log2 decayed mass without IEEE-754 underflow or clamping (CE-22).
func contextDecayedLog2Mass(st *NumericStatsState, refTSMS int64, halfLifeSecs float64) float64 {
	baseW := st.EffectiveWeight
	if baseW <= 0.0 {
		baseW = float64(st.Count)
	}
	if !IsFinite(baseW) || baseW <= 0.0 {
		return math.Inf(-1)
	}
	dtMS := SaturatingSubInt64(refTSMS, st.LastTSMS)
	if dtMS < 0 {
		dtMS = 0
	}
	dtSecs := float64(dtMS) / 1000.0
	return math.Log2(baseW) - (dtSecs / halfLifeSecs)
}

func pickContextualEvictionVictim(contexts map[string]*NumericStatsState, refTSMS int64, decayHalfLifeSecs *float64) (string, bool) {
	victim := ""
	var victimSt *NumericStatsState
	found := false
	for k, st := range contexts {
		if st == nil {
			continue
		}
		if !found {
			victim = k
			victimSt = st
			found = true
			continue
		}
		var cmp int
		if decayHalfLifeSecs != nil {
			hl := *decayHalfLifeSecs
			cmp = totalCmpF64(
				contextDecayedLog2Mass(st, refTSMS, hl),
				contextDecayedLog2Mass(victimSt, refTSMS, hl),
			)
		} else {
			if st.Count < victimSt.Count {
				cmp = -1
			} else if st.Count > victimSt.Count {
				cmp = 1
			}
		}
		if cmp == 0 {
			if st.LastTSMS < victimSt.LastTSMS {
				cmp = -1
			} else if st.LastTSMS > victimSt.LastTSMS {
				cmp = 1
			}
		}
		if cmp == 0 {
			cmp = strings.Compare(k, victim)
		}
		if cmp < 0 {
			victim = k
			victimSt = st
		}
	}
	return victim, found
}

// Observe atomically updates both global and per-context NumericStatsState, performing
// deterministic log2-mass or count-based eviction only after candidate updates succeed.
func (s *ContextualNumericState) Observe(context string, value float64, tsMS int64, clampSigma, decayHalfLifeSecs *float64) error {
	if len(context) == 0 || len(context) > MaxContextKeyLen {
		return fmt.Errorf("contextual_numeric context key length must be in 1..=%d", MaxContextKeyLen)
	}
	if err := ValidateSafeF64("contextual_numeric value", value); err != nil {
		return err
	}
	effClamp := clampSigma
	if effClamp == nil {
		effClamp = s.ClampSigma
	}
	effDecay := decayHalfLifeSecs
	if effDecay == nil {
		effDecay = s.DecayHalfLifeSecs
	}
	if err := validateContextualParams(s.MaxContexts, effClamp, effDecay); err != nil {
		return err
	}
	if s.TotalCount > 0 && !floatPtrEqual(effDecay, s.DecayHalfLifeSecs) {
		return fmt.Errorf("contextual_numeric decay_half_life_secs cannot be changed after observations exist")
	}
	if err := s.Validate(); err != nil {
		return err
	}
	nextTotal, ok := CheckedAddUint64(s.TotalCount, 1)
	if !ok {
		return fmt.Errorf("contextual_numeric total_count overflowed uint64")
	}

	// Compute candidate global + context updates BEFORE mutating or evicting so errors remain atomic.
	nextGlobal := *(s.Global.Clone().(*NumericStatsState))
	if err := nextGlobal.ObserveWithOptions(value, tsMS, effClamp, effDecay); err != nil {
		return err
	}

	existingCtx, isExisting := s.Contexts[context]
	var nextCtx *NumericStatsState
	if isExisting && existingCtx != nil {
		nextCtx = existingCtx.Clone().(*NumericStatsState)
	} else {
		nextCtx = &NumericStatsState{}
		if effDecay != nil {
			v := *effDecay
			nextCtx.DecayHalfLifeSecs = &v
		}
	}
	if err := nextCtx.ObserveWithOptions(value, tsMS, effClamp, effDecay); err != nil {
		return err
	}

	if s.Contexts == nil {
		s.Contexts = make(map[string]*NumericStatsState)
	}
	if !isExisting && len(s.Contexts) >= s.MaxContexts {
		if victim, found := pickContextualEvictionVictim(s.Contexts, nextGlobal.LastTSMS, effDecay); found {
			delete(s.Contexts, victim)
			s.EvictedContexts = SaturatingAddUint64(s.EvictedContexts, 1)
		}
	}

	if clampSigma != nil {
		v := *clampSigma
		s.ClampSigma = &v
	}
	if decayHalfLifeSecs != nil {
		v := *decayHalfLifeSecs
		s.DecayHalfLifeSecs = &v
	}
	s.Global = nextGlobal
	s.Contexts[context] = nextCtx
	s.TotalCount = nextTotal
	return nil
}

// Merge implements FeatureState.Merge.
func (s *ContextualNumericState) Merge(other FeatureState) error {
	if other == nil {
		return fmt.Errorf("%w: expected %s, got nil", ErrFeatureTypeMismatch, s.Type())
	}
	o, ok := other.(*ContextualNumericState)
	if !ok {
		return fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, s.Type(), other.Type())
	}
	if o == nil {
		return fmt.Errorf("%w: expected %s, got nil", ErrFeatureTypeMismatch, s.Type())
	}
	return s.MergeContextual(o)
}

// MergeContextual algebraically merges another ContextualNumericState atomically into s.
func (s *ContextualNumericState) MergeContextual(other *ContextualNumericState) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if other == nil {
		return nil
	}
	if err := other.Validate(); err != nil {
		return err
	}
	if other.TotalCount == 0 {
		return nil
	}
	if !floatPtrEqual(s.DecayHalfLifeSecs, other.DecayHalfLifeSecs) &&
		(s.TotalCount > 0 || s.DecayHalfLifeSecs != nil) {
		return fmt.Errorf("cannot merge contextual_numeric states with different decay_half_life_secs")
	}
	nextTotal, ok := CheckedAddUint64(s.TotalCount, other.TotalCount)
	if !ok {
		return fmt.Errorf("contextual_numeric total_count overflowed uint64")
	}
	effDecay := s.DecayHalfLifeSecs
	if effDecay == nil {
		effDecay = other.DecayHalfLifeSecs
	}
	effClamp := s.ClampSigma
	if effClamp == nil {
		effClamp = other.ClampSigma
	}

	// Merge into candidate copies first so any error leaves s untouched.
	nextGlobal := *(s.Global.Clone().(*NumericStatsState))
	if err := nextGlobal.MergeNumeric(&other.Global); err != nil {
		return err
	}

	nextContexts := make(map[string]*NumericStatsState, len(s.Contexts)+len(other.Contexts))
	for k, st := range s.Contexts {
		if st != nil {
			nextContexts[k] = st.Clone().(*NumericStatsState)
		}
	}

	otherKeys := make([]string, 0, len(other.Contexts))
	for k := range other.Contexts {
		otherKeys = append(otherKeys, k)
	}
	sort.Strings(otherKeys)

	for _, ctx := range otherKeys {
		st := other.Contexts[ctx]
		if st == nil {
			continue
		}
		if existing, exists := nextContexts[ctx]; exists {
			if err := existing.MergeNumeric(st); err != nil {
				return err
			}
		} else {
			cloned := st.Clone().(*NumericStatsState)
			if cloned.DecayHalfLifeSecs == nil && effDecay != nil {
				v := *effDecay
				cloned.DecayHalfLifeSecs = &v
				if cloned.Count > 0 && cloned.EffectiveWeight <= 0.0 {
					cloned.EffectiveWeight = float64(cloned.Count)
					cloned.EffectiveWeightSq = float64(cloned.Count)
				}
			}
			nextContexts[ctx] = cloned
		}
	}

	var evictedInc uint64
	refTS := nextGlobal.LastTSMS
	for len(nextContexts) > s.MaxContexts {
		victim, found := pickContextualEvictionVictim(nextContexts, refTS, effDecay)
		if !found {
			break
		}
		delete(nextContexts, victim)
		evictedInc = SaturatingAddUint64(evictedInc, 1)
	}

	s.Global = nextGlobal
	s.Contexts = nextContexts
	if effDecay != nil {
		v := *effDecay
		s.DecayHalfLifeSecs = &v
	} else {
		s.DecayHalfLifeSecs = nil
	}
	if effClamp != nil {
		v := *effClamp
		s.ClampSigma = &v
	} else {
		s.ClampSigma = nil
	}
	s.TotalCount = nextTotal
	s.EvictedContexts = SaturatingAddUint64(SaturatingAddUint64(s.EvictedContexts, other.EvictedContexts), evictedInc)
	return nil
}

// Evaluate implements FeatureState.Evaluate.
func (s *ContextualNumericState) Evaluate(feature string, obs Observation, _ int64, minSamples *uint64, dir ScoreDirection) (*FeatureEval, error) {
	if obs.Kind != ObsContextual {
		return nil, fmt.Errorf("%w: contextual_numeric expects contextual observation, got %s", ErrFeatureTypeMismatch, obs.Kind)
	}
	if dir == "" {
		dir = DirectionBoth
	}
	return s.EvaluateContext(feature, obs.Context, obs.Value, minSamples, dir)
}

// EvaluateContext scores (context, value) against the context-specific NumericStatsState when
// scorable (>= 3 samples), otherwise falls back to Global and applies the >= 0.40 unseen-context
// novelty signal when len(Contexts) >= 2 && TotalCount >= 10.
func (s *ContextualNumericState) EvaluateContext(feature, context string, value float64, minSamples *uint64, dir ScoreDirection) (*FeatureEval, error) {
	if len(context) == 0 || len(context) > MaxContextKeyLen {
		return nil, fmt.Errorf("contextual_numeric context key length must be in 1..=%d", MaxContextKeyLen)
	}
	if err := ValidateSafeF64("contextual_numeric evaluation value", value); err != nil {
		return nil, err
	}
	if dir == "" {
		dir = DirectionBoth
	}
	if err := validateContextualParams(s.MaxContexts, s.ClampSigma, s.DecayHalfLifeSecs); err != nil {
		return nil, err
	}
	if err := validateNestedNumeric("contextual_numeric.global", "", &s.Global, s.DecayHalfLifeSecs); err != nil {
		return nil, err
	}
	ctxSt := s.Contexts[context]
	if ctxSt != nil {
		if err := validateNestedNumeric("contextual_numeric.contexts", context, ctxSt, s.DecayHalfLifeSecs); err != nil {
			return nil, err
		}
	}

	if ctxSt != nil && ctxSt.Count >= 3 {
		fe, err := ctxSt.EvaluateValue(feature, value, minSamples, dir)
		if err != nil {
			return nil, err
		}
		fe.PrimitiveType = PrimitiveContextualNumeric
		if fe.Metrics == nil {
			fe.Metrics = make(map[string]any)
		}
		fe.Metrics["context"] = context
		fe.Metrics["context_seen"] = true
		fe.Metrics["context_count"] = ctxSt.Count
		fe.Metrics["global_mean"] = s.Global.Mean
		fe.Metrics["global_std_dev"] = s.Global.ScoringStdDev()
		fe.Metrics["known_contexts"] = len(s.Contexts)
		return fe, nil
	}

	// Cold or unseen context: score against global distribution if available, while keeping
	// effective_samples = ctxCount (< 3) so peer fallback can blend the peer's context baseline.
	var ctxCount uint64
	if ctxSt != nil {
		ctxCount = ctxSt.Count
	}
	contextSeen := ctxCount > 0
	var reasons []string
	score := 0.0
	if s.Global.Count >= 3 {
		gFE, err := s.Global.EvaluateValue(feature, value, minSamples, dir)
		if err != nil {
			return nil, err
		}
		for _, r := range gFE.Reasons {
			reasons = append(reasons, "global_fallback: "+r)
		}
		score = gFE.Score
	}
	if !contextSeen && len(s.Contexts) >= 2 && s.TotalCount >= 10 {
		score = math.Max(score, 0.40)
		reasons = append(reasons, fmt.Sprintf("unseen_context (context='%s', known_contexts=%d)", context, len(s.Contexts)))
	}

	anomalyScore := ClampF64(score, 0.0, 1.0)
	mat := MaturityFromSamples(ctxCount, minSamples)
	status := "ok"
	if mat == MaturityCold {
		status = "cold"
	}
	return &FeatureEval{
		Feature:          feature,
		PrimitiveType:    PrimitiveContextualNumeric,
		Status:           status,
		Maturity:         mat,
		EffectiveSamples: ctxCount,
		Score:            anomalyScore,
		Severity:         SeverityFromScore(anomalyScore),
		Reasons:          reasons,
		Unscorable:       true,
		InGate:           true,
		Metrics: map[string]any{
			"observed":       value,
			"context":        context,
			"context_seen":   contextSeen,
			"context_count":  ctxCount,
			"global_mean":    s.Global.Mean,
			"global_std_dev": s.Global.ScoringStdDev(),
			"global_count":   s.Global.Count,
			"known_contexts": len(s.Contexts),
			"direction":      string(dir),
		},
	}, nil
}
