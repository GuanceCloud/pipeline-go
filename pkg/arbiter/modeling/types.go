package modeling

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
)

const (
	// MaxFeatureBytes is the maximum encoded payload size per feature (64 KiB).
	MaxFeatureBytes = 65536

	// MaxDecompressedFeatureBytes is the maximum uncompressed JSON payload size per feature (512 KiB),
	// enforced symmetrically in both EncodeFeature (before gzipping) and DecodeFeature (on decompression).
	MaxDecompressedFeatureBytes = MaxFeatureBytes * 8

	// MaxEntityBytes is the maximum aggregate state size per entity (256 KiB).
	MaxEntityBytes = 262144

	// MaxFeaturesPerEntity is the maximum number of features stored on a single entity.
	MaxFeaturesPerEntity = 256

	// MaxEntityKeyBytes is the maximum byte length of an entity key.
	MaxEntityKeyBytes = 512

	// MaxFallbackKeys is the maximum number of peer fallback keys allowed per request or spec.
	MaxFallbackKeys = 16

	// MaxFeatureNameBytes is the maximum byte length of a feature name.
	MaxFeatureNameBytes = 128

	// DefaultUnknownEntityScore is the default anomaly score assigned to unknown/missing baselines.
	DefaultUnknownEntityScore = 0.65

	// DefaultElevatedThreshold is the default per-feature elevated anomaly score threshold.
	DefaultElevatedThreshold = 0.50

	// DefaultBoostPerExtraElevated is the default boost for MaxWithBoost aggregation.
	DefaultBoostPerExtraElevated = 0.08

	// DefaultShrinkageK is the default Empirical Bayes shrinkage strength K.
	DefaultShrinkageK = 10.0

	// DefaultPeerBlendWeight is the default peer blend weight for AlwaysBlend/DualMax modes.
	DefaultPeerBlendWeight = 0.35

	// DefaultSoftMaxTemp is the default temperature for AggSoftMax aggregation.
	DefaultSoftMaxTemp = 0.20

	// DefaultRollupMaxMembers is the deterministic maximum member cap N_max for peer rollups.
	DefaultRollupMaxMembers = 4000

	// DefaultRollupMinMembers is the minimum member count required to materialize a peer rollup.
	DefaultRollupMinMembers = 3
)

var (
	// ErrFeatureQuotaExceeded indicates an encoded feature exceeded MaxFeatureBytes (64 KiB).
	ErrFeatureQuotaExceeded = errors.New("feature encoded size exceeds 64 KiB quota")

	// ErrEntityQuotaExceeded indicates an entity exceeded MaxEntityBytes (256 KiB).
	ErrEntityQuotaExceeded = errors.New("entity state size exceeds 256 KiB quota")

	// ErrFeatureTypeMismatch indicates an op, merge, or observation did not match the feature's primitive type.
	ErrFeatureTypeMismatch = errors.New("feature primitive type mismatch")

	// ErrInsufficientRollupMembers indicates fewer than minMembers eligible entities were available for rollup.
	ErrInsufficientRollupMembers = errors.New("insufficient eligible members for peer rollup")

	// ErrUnloadedFeature indicates a feature exists in EntityMeta.FeatureManifest but is not loaded in Features.
	ErrUnloadedFeature = errors.New("feature exists in entity manifest but is not loaded in state")
)

func validateEntityKey(key string) error {
	if len(key) == 0 || len(key) > MaxEntityKeyBytes {
		return fmt.Errorf("entity_key length (%d) must be in 1..=%d", len(key), MaxEntityKeyBytes)
	}
	if strings.IndexByte(key, 0) >= 0 {
		return fmt.Errorf("entity_key must not contain NUL byte")
	}
	return nil
}

func validateFeatureName(name string) error {
	if len(name) == 0 || len(name) > MaxFeatureNameBytes {
		return fmt.Errorf("feature name %q length must be in 1..=%d", name, MaxFeatureNameBytes)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '.' || c == ':'
		if !ok {
			return fmt.Errorf("feature name %q contains invalid character %q", name, c)
		}
	}
	return nil
}

func validateFallbackKeys(keys []string) error {
	if len(keys) > MaxFallbackKeys {
		return fmt.Errorf("fallback_keys count (%d) exceeds maximum %d", len(keys), MaxFallbackKeys)
	}
	for _, k := range keys {
		if k != "" {
			if len(k) > MaxEntityKeyBytes {
				return fmt.Errorf("fallback key length (%d) exceeds maximum %d", len(k), MaxEntityKeyBytes)
			}
			if strings.IndexByte(k, 0) >= 0 {
				return fmt.Errorf("fallback key must not contain NUL byte")
			}
		}
	}
	return nil
}

// PrimitiveType identifies one of the 11 ModelKV statistical primitives (7 Wave-1 + 4 Wave-2).
type PrimitiveType string

const (
	PrimitiveNumericStats      PrimitiveType = "numeric_stats"
	PrimitiveRateStats         PrimitiveType = "rate_stats"
	PrimitiveChangePoint       PrimitiveType = "change_point"
	PrimitiveRollingWindow     PrimitiveType = "rolling_window"
	PrimitiveRollingDistinct   PrimitiveType = "rolling_distinct"
	PrimitivePeriodicProfile   PrimitiveType = "periodic_profile"
	PrimitiveCategoryFreq      PrimitiveType = "category_freq"
	PrimitiveEMA               PrimitiveType = "ema"
	PrimitiveHyperLogLog       PrimitiveType = "hyperloglog"
	PrimitiveContextualNumeric PrimitiveType = "contextual_numeric"
	PrimitiveQuantile          PrimitiveType = "quantile"
)

// Valid reports whether pt is one of the 11 supported ModelKV primitive types.
func (pt PrimitiveType) Valid() bool {
	switch pt {
	case PrimitiveNumericStats,
		PrimitiveRateStats,
		PrimitiveChangePoint,
		PrimitiveRollingWindow,
		PrimitiveRollingDistinct,
		PrimitivePeriodicProfile,
		PrimitiveCategoryFreq,
		PrimitiveEMA,
		PrimitiveHyperLogLog,
		PrimitiveContextualNumeric,
		PrimitiveQuantile:
		return true
	default:
		return false
	}
}

// SupportsDirection reports whether directional scoring applies to pt.
func (pt PrimitiveType) SupportsDirection() bool {
	switch pt {
	case PrimitiveNumericStats,
		PrimitiveRateStats,
		PrimitiveChangePoint,
		PrimitiveRollingWindow,
		PrimitiveRollingDistinct,
		PrimitivePeriodicProfile,
		PrimitiveEMA,
		PrimitiveContextualNumeric,
		PrimitiveQuantile:
		return true
	default:
		return false
	}
}

// DefaultDirection returns the default ScoreDirection for pt.
func (pt PrimitiveType) DefaultDirection() ScoreDirection {
	switch pt {
	case PrimitiveRollingWindow, PrimitiveRollingDistinct:
		return DirectionUpper
	default:
		return DirectionBoth
	}
}

// Maturity represents baseline sample maturity.
type Maturity string

const (
	MaturityCold    Maturity = "cold"
	MaturityWarming Maturity = "warming"
	MaturityMature  Maturity = "mature"
)

// Rank returns a total ordering index (Cold=0 < Warming=1 < Mature=2).
func (m Maturity) Rank() int {
	switch m {
	case MaturityWarming:
		return 1
	case MaturityMature:
		return 2
	default:
		return 0
	}
}

// MaturityFromSamples maps observation count and optional minSamples threshold to Maturity,
// matching ModelKV's maturity_from_samples(samples, min_samples).
func MaturityFromSamples(samples uint64, minSamples *uint64) Maturity {
	matureAt := uint64(20)
	if minSamples != nil {
		matureAt = *minSamples
	}
	if matureAt < 5 {
		matureAt = 5
	}
	if samples < 5 {
		return MaturityCold
	}
	if samples < matureAt {
		return MaturityWarming
	}
	return MaturityMature
}

// SeverityFromScore maps a [0, 1] anomaly score to a severity label.
func SeverityFromScore(score float64) string {
	if score >= 0.80 {
		return "high"
	}
	if score >= 0.50 {
		return "medium"
	}
	if score >= 0.25 {
		return "low"
	}
	return "normal"
}

// ScoreDirection controls one-sided vs two-sided anomaly scoring.
type ScoreDirection string

const (
	DirectionBoth  ScoreDirection = "both"
	DirectionUpper ScoreDirection = "upper"
	DirectionLower ScoreDirection = "lower"
)

// Valid reports whether d is a valid ScoreDirection.
func (d ScoreDirection) Valid() bool {
	return d == "" || d == DirectionBoth || d == DirectionUpper || d == DirectionLower
}

// GateBehavior controls how a feature reacts when an entity update is blocked by UpdateGate.
type GateBehavior string

const (
	GateNormal     GateBehavior = "normal"
	GateWindowOnly GateBehavior = "window_only"
)

// PeerCompareMode controls how peer baselines combine with the primary entity baseline.
type PeerCompareMode string

const (
	PeerColdOnly    PeerCompareMode = "cold_only"
	PeerAlwaysBlend PeerCompareMode = "always_blend"
	PeerDualMax     PeerCompareMode = "dual_max"
)

// ScoreAggregation controls how per-feature anomaly scores combine into an entity score.
type ScoreAggregation string

const (
	AggMax          ScoreAggregation = "max"
	AggMaxWithBoost ScoreAggregation = "max_with_boost"
	AggWeightedMean ScoreAggregation = "weighted_mean"
	AggSoftMax      ScoreAggregation = "softmax"
)

// Pointer helpers for ergonomic spec construction.
func Float64Ptr(v float64) *float64 { return &v }
func Uint64Ptr(v uint64) *uint64    { return &v }
func IntPtr(v int) *int             { return &v }
func Int32Ptr(v int32) *int32       { return &v }
func Uint8Ptr(v uint8) *uint8       { return &v }
func BoolPtr(v bool) *bool          { return &v }

// FeatureSpec declares a single feature's primitive type, defaults, scoring knobs, and gate behavior.
type FeatureSpec struct {
	Type              PrimitiveType  `json:"type"`
	MinSamples        *uint64        `json:"min_samples,omitempty"`
	Direction         ScoreDirection `json:"direction,omitempty"`
	Weight            *float64       `json:"weight,omitempty"`
	IncludeInGate     *bool          `json:"include_in_gate,omitempty"`
	ElevatedThreshold *float64       `json:"elevated_threshold,omitempty"`
	GateBehavior      GateBehavior   `json:"gate_behavior,omitempty"`

	// NumericStats / RateStats / PeriodicProfile / CategoryFreq / ContextualNumeric
	ClampSigma        *float64 `json:"clamp_sigma,omitempty"`
	DecayHalfLifeSecs *float64 `json:"decay_half_life_secs,omitempty"`

	// EMA
	HalfLifeSecs *float64 `json:"half_life_secs,omitempty"`

	// ContextualNumeric
	MaxContexts *int `json:"max_contexts,omitempty"`

	// Quantile
	MaxCentroids *int `json:"max_centroids,omitempty"`

	// RateStats
	PriorAlpha *float64 `json:"prior_alpha,omitempty"`
	PriorBeta  *float64 `json:"prior_beta,omitempty"`

	// ChangePoint
	DriftK     *float64 `json:"drift_k,omitempty"`
	ThresholdH *float64 `json:"threshold_h,omitempty"`
	AutoReset  *bool    `json:"auto_reset,omitempty"`

	// RollingWindow / RollingDistinct
	BucketSecs        *uint64  `json:"bucket_secs,omitempty"`
	NumBuckets        *int     `json:"num_buckets,omitempty"`
	ExactThreshold    *int     `json:"exact_threshold,omitempty"`
	Precision         *uint8   `json:"precision,omitempty"`
	HistoryClampSigma *float64 `json:"history_clamp_sigma,omitempty"`

	// PeriodicProfile
	Cycle        PeriodicCycle `json:"cycle,omitempty"`
	TzOffsetMins *int32        `json:"tz_offset_mins,omitempty"`

	// CategoryFreq
	MaxEntries    *int    `json:"max_entries,omitempty"`
	SubkeyTTLSecs *uint64 `json:"subkey_ttl_secs,omitempty"`
}

// EffectiveWeight returns the feature's aggregation weight (defaults to 1.0).
func (fs FeatureSpec) EffectiveWeight() float64 {
	if fs.Weight != nil {
		return *fs.Weight
	}
	return 1.0
}

// EffectiveIncludeInGate reports whether this feature participates in UpdateGate scoring (defaults to true).
func (fs FeatureSpec) EffectiveIncludeInGate() bool {
	if fs.IncludeInGate != nil {
		return *fs.IncludeInGate
	}
	return true
}

// EffectiveGateBehavior returns the normalized GateBehavior (defaults to GateNormal).
func (fs FeatureSpec) EffectiveGateBehavior() GateBehavior {
	if fs.GateBehavior == GateWindowOnly {
		return GateWindowOnly
	}
	return GateNormal
}

// Validate enforces all ModelKV parameter bounds and Wave-1 storage quotas on a FeatureSpec.
func (fs FeatureSpec) Validate(name string) error {
	if fs.Type != "" && !fs.Type.Valid() {
		return fmt.Errorf("feature %q: unknown primitive type %q", name, fs.Type)
	}
	if fs.MinSamples != nil && *fs.MinSamples > 10_000_000 {
		return fmt.Errorf("feature %q: min_samples (%d) exceeds maximum 10000000", name, *fs.MinSamples)
	}
	if fs.Direction != "" && !fs.Direction.Valid() {
		return fmt.Errorf("feature %q: invalid direction %q", name, fs.Direction)
	}
	if fs.Direction != "" && fs.Direction != DirectionBoth && fs.Type != "" && !fs.Type.SupportsDirection() {
		return fmt.Errorf("feature %q: direction %q not supported for %q", name, fs.Direction, fs.Type)
	}
	if fs.Weight != nil && (!IsFinite(*fs.Weight) || *fs.Weight < 0.0 || *fs.Weight > 1.0) {
		return fmt.Errorf("feature %q: weight must be finite and in [0.0, 1.0]", name)
	}
	if fs.ElevatedThreshold != nil && (!IsFinite(*fs.ElevatedThreshold) || *fs.ElevatedThreshold <= 0.0 || *fs.ElevatedThreshold >= 1.0) {
		return fmt.Errorf("feature %q: elevated_threshold must be finite and in (0.0, 1.0)", name)
	}
	if fs.GateBehavior == GateWindowOnly {
		if fs.Type != "" && fs.Type != PrimitiveRollingWindow && fs.Type != PrimitiveRollingDistinct {
			return fmt.Errorf("feature %q: gate_behavior 'window_only' is only valid for rolling_window and rolling_distinct (got %q)", name, fs.Type)
		}
	} else if fs.GateBehavior != "" && fs.GateBehavior != GateNormal && fs.GateBehavior != "block" {
		return fmt.Errorf("feature %q: invalid gate_behavior %q", name, fs.GateBehavior)
	}
	if fs.ClampSigma != nil && (!IsFinite(*fs.ClampSigma) || *fs.ClampSigma < 1.0) {
		return fmt.Errorf("feature %q: clamp_sigma must be finite and >= 1.0", name)
	}
	if fs.DecayHalfLifeSecs != nil {
		hl := *fs.DecayHalfLifeSecs
		if !IsFinite(hl) || hl <= 0.0 || hl > float64(MaxTTLSecs) {
			return fmt.Errorf("feature %q: decay_half_life_secs must be finite and in (0, %d]", name, MaxTTLSecs)
		}
	}
	if fs.HalfLifeSecs != nil {
		hl := *fs.HalfLifeSecs
		if !IsFinite(hl) || hl <= 0.0 || hl > float64(MaxTTLSecs) {
			return fmt.Errorf("feature %q: half_life_secs must be finite and in (0, %d]", name, MaxTTLSecs)
		}
	}
	if fs.MaxContexts != nil && (*fs.MaxContexts < MinMaxContexts || *fs.MaxContexts > MaxAllowedContexts) {
		return fmt.Errorf("feature %q: contextual_numeric max_contexts must be in %d..=%d", name, MinMaxContexts, MaxAllowedContexts)
	}
	if fs.MaxCentroids != nil && (*fs.MaxCentroids < MinAllowedCentroids || *fs.MaxCentroids > MaxAllowedCentroids) {
		return fmt.Errorf("feature %q: max_centroids must be in %d..=%d", name, MinAllowedCentroids, MaxAllowedCentroids)
	}
	if fs.PriorAlpha != nil || fs.PriorBeta != nil {
		a := DefaultPriorAlpha
		b := DefaultPriorBeta
		if fs.PriorAlpha != nil {
			a = *fs.PriorAlpha
		}
		if fs.PriorBeta != nil {
			b = *fs.PriorBeta
		}
		if err := validateRateParams(a, b, nil); err != nil {
			return fmt.Errorf("feature %q: %w", name, err)
		}
	}
	if fs.DriftK != nil && (!IsFinite(*fs.DriftK) || *fs.DriftK <= 0.0 || *fs.DriftK > 10.0) {
		return fmt.Errorf("feature %q: drift_k must be finite and in (0, 10]", name)
	}
	if fs.ThresholdH != nil && (!IsFinite(*fs.ThresholdH) || *fs.ThresholdH <= 0.5 || *fs.ThresholdH > 100.0) {
		return fmt.Errorf("feature %q: threshold_h must be finite and in (0.5, 100]", name)
	}
	if fs.BucketSecs != nil && (*fs.BucketSecs == 0 || *fs.BucketSecs > 86400) {
		return fmt.Errorf("feature %q: bucket_secs must be in 1..=86400", name)
	}
	if fs.NumBuckets != nil {
		maxB := MaxAllowedWindowBuckets
		if fs.Type == PrimitiveRollingDistinct {
			maxB = MaxAllowedDistinctBuckets
		}
		if *fs.NumBuckets <= 0 || *fs.NumBuckets > maxB {
			return fmt.Errorf("feature %q: num_buckets must be in 1..=%d", name, maxB)
		}
	}
	if fs.ExactThreshold != nil && (*fs.ExactThreshold < MinDistinctExactThreshold || *fs.ExactThreshold > MaxDistinctExactThreshold) {
		return fmt.Errorf("feature %q: exact_threshold must be in %d..=%d", name, MinDistinctExactThreshold, MaxDistinctExactThreshold)
	}
	if fs.Precision != nil {
		switch fs.Type {
		case PrimitiveRollingDistinct:
			if *fs.Precision < MinDistinctPrecision || *fs.Precision > MaxDistinctPrecision {
				return fmt.Errorf("feature %q: rolling_distinct precision must be in %d..=%d", name, MinDistinctPrecision, MaxDistinctPrecision)
			}
		case PrimitiveHyperLogLog:
			if *fs.Precision < MinHLLPrecision || *fs.Precision > MaxHLLPrecision {
				return fmt.Errorf("feature %q: HLL precision must be in %d..=%d", name, MinHLLPrecision, MaxHLLPrecision)
			}
		default:
			if *fs.Precision < MinDistinctPrecision || *fs.Precision > MaxHLLPrecision {
				return fmt.Errorf("feature %q: precision must be in %d..=%d", name, MinDistinctPrecision, MaxHLLPrecision)
			}
		}
	}
	if fs.HistoryClampSigma != nil && (!IsFinite(*fs.HistoryClampSigma) || *fs.HistoryClampSigma < 1.0) {
		return fmt.Errorf("feature %q: history_clamp_sigma must be finite and >= 1.0", name)
	}
	if fs.Type == PrimitiveRollingDistinct {
		nb := DefaultDistinctNumBuckets
		if fs.NumBuckets != nil {
			nb = *fs.NumBuckets
		}
		et := DefaultDistinctExactThreshold
		if fs.ExactThreshold != nil {
			et = *fs.ExactThreshold
		}
		p := DefaultDistinctPrecision
		if fs.Precision != nil {
			p = *fs.Precision
		}
		if err := validateRollingDistinctProductCap(nb, et, p); err != nil {
			return fmt.Errorf("feature %q: %w", name, err)
		}
	}
	if fs.Cycle != "" && !fs.Cycle.Valid() {
		return fmt.Errorf("feature %q: invalid periodic cycle %q", name, fs.Cycle)
	}
	if fs.TzOffsetMins != nil && (*fs.TzOffsetMins < -720 || *fs.TzOffsetMins > 840) {
		return fmt.Errorf("feature %q: tz_offset_mins must be in -720..=840", name)
	}
	if fs.MaxEntries != nil && (*fs.MaxEntries <= 0 || *fs.MaxEntries > MaxAllowedCategoryEntries) {
		return fmt.Errorf("feature %q: max_entries must be in 1..=%d", name, MaxAllowedCategoryEntries)
	}
	if fs.SubkeyTTLSecs != nil && (*fs.SubkeyTTLSecs == 0 || *fs.SubkeyTTLSecs > MaxTTLSecs) {
		return fmt.Errorf("feature %q: subkey_ttl_secs must be in 1..=%d", name, MaxTTLSecs)
	}
	return nil
}

// UpdateGateSpec configures the anti-poisoning update gate.
type UpdateGateSpec struct {
	MaxAnomalyScore float64 `json:"max_anomaly_score"`
	ColdBypass      bool    `json:"cold_bypass"`
}

// Validate checks UpdateGateSpec bounds.
func (g *UpdateGateSpec) Validate() error {
	if g == nil {
		return nil
	}
	if !IsFinite(g.MaxAnomalyScore) || g.MaxAnomalyScore < 0.0 || g.MaxAnomalyScore > 1.0 {
		return fmt.Errorf("update_gate max_anomaly_score must be finite and in [0.0, 1.0]")
	}
	return nil
}

// PeerFallbackSpec configures Empirical Bayes hierarchical peer fallback.
// ShrinkageKPtr and PeerBlendWeightPtr allow callers (and JSON decoding) to distinguish
// an explicit 0.0 from an omitted field while keeping the flat float64 fields compatible.
type PeerFallbackSpec struct {
	Order                []string        `json:"order,omitempty"`
	ShrinkageK           float64         `json:"shrinkage_k,omitempty"`
	ShrinkageKPtr        *float64        `json:"-"`
	MinPeerSamples       uint64          `json:"min_peer_samples,omitempty"`
	PeerBlendWeight      float64         `json:"peer_blend_weight,omitempty"`
	PeerBlendWeightPtr   *float64        `json:"-"`
	Mode                 PeerCompareMode `json:"mode,omitempty"`
	ExcludeCurrentEntity bool            `json:"exclude_current_entity,omitempty"`
}

type peerFallbackWire struct {
	Order                []string        `json:"order,omitempty"`
	ShrinkageK           *float64        `json:"shrinkage_k,omitempty"`
	MinPeerSamples       uint64          `json:"min_peer_samples,omitempty"`
	PeerBlendWeight      *float64        `json:"peer_blend_weight,omitempty"`
	Mode                 PeerCompareMode `json:"mode,omitempty"`
	ExcludeCurrentEntity bool            `json:"exclude_current_entity,omitempty"`
}

// MarshalJSON preserves explicit zero values when ShrinkageKPtr / PeerBlendWeightPtr are set.
func (p PeerFallbackSpec) MarshalJSON() ([]byte, error) {
	wire := peerFallbackWire{
		Order:                p.Order,
		MinPeerSamples:       p.MinPeerSamples,
		Mode:                 p.Mode,
		ExcludeCurrentEntity: p.ExcludeCurrentEntity,
	}
	if p.ShrinkageKPtr != nil {
		v := *p.ShrinkageKPtr
		wire.ShrinkageK = &v
	} else if p.ShrinkageK != 0 {
		v := p.ShrinkageK
		wire.ShrinkageK = &v
	}
	if p.PeerBlendWeightPtr != nil {
		v := *p.PeerBlendWeightPtr
		wire.PeerBlendWeight = &v
	} else if p.PeerBlendWeight != 0 {
		v := p.PeerBlendWeight
		wire.PeerBlendWeight = &v
	}
	return json.Marshal(wire)
}

// UnmarshalJSON populates both flat and pointer fields so explicit JSON 0.0 is preserved.
func (p *PeerFallbackSpec) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("peer_fallback JSON must be an object")
	}
	var wire peerFallbackWire
	if err := json.Unmarshal(trimmed, &wire); err != nil {
		return err
	}
	out := PeerFallbackSpec{
		Order:                wire.Order,
		MinPeerSamples:       wire.MinPeerSamples,
		Mode:                 wire.Mode,
		ExcludeCurrentEntity: wire.ExcludeCurrentEntity,
	}
	if wire.ShrinkageK != nil {
		v := *wire.ShrinkageK
		out.ShrinkageK = v
		out.ShrinkageKPtr = &v
	}
	if wire.PeerBlendWeight != nil {
		v := *wire.PeerBlendWeight
		out.PeerBlendWeight = v
		out.PeerBlendWeightPtr = &v
	}
	*p = out
	return nil
}

// EffectiveShrinkageK returns ShrinkageK clamped into [0.1, 10000.0], defaulting to 10.0.
// An explicit ShrinkageKPtr == 0.0 is clamped to 0.1 (matching ModelKV Rust).
func (p *PeerFallbackSpec) EffectiveShrinkageK() float64 {
	if p == nil {
		return DefaultShrinkageK
	}
	if p.ShrinkageKPtr != nil {
		if !IsFinite(*p.ShrinkageKPtr) {
			return DefaultShrinkageK
		}
		return ClampF64(*p.ShrinkageKPtr, 0.1, 10000.0)
	}
	if !IsFinite(p.ShrinkageK) || p.ShrinkageK <= 0.0 {
		return DefaultShrinkageK
	}
	return ClampF64(p.ShrinkageK, 0.1, 10000.0)
}

// EffectivePeerBlendWeight returns PeerBlendWeight in [0.0, 1.0], defaulting to 0.35 when omitted.
// An explicit PeerBlendWeightPtr == 0.0 is preserved as 0.0 (matching ModelKV Rust).
func (p *PeerFallbackSpec) EffectivePeerBlendWeight() float64 {
	if p == nil {
		return DefaultPeerBlendWeight
	}
	if p.PeerBlendWeightPtr != nil {
		if !IsFinite(*p.PeerBlendWeightPtr) {
			return DefaultPeerBlendWeight
		}
		return ClampF64(*p.PeerBlendWeightPtr, 0.0, 1.0)
	}
	if !IsFinite(p.PeerBlendWeight) || p.PeerBlendWeight <= 0.0 {
		return DefaultPeerBlendWeight
	}
	return ClampF64(p.PeerBlendWeight, 0.0, 1.0)
}

// EffectiveMode returns the peer comparison mode (defaults to PeerColdOnly).
func (p *PeerFallbackSpec) EffectiveMode() PeerCompareMode {
	if p == nil || p.Mode == "" {
		return PeerColdOnly
	}
	return p.Mode
}

// Validate checks PeerFallbackSpec bounds.
func (p *PeerFallbackSpec) Validate() error {
	if p == nil {
		return nil
	}
	if err := validateFallbackKeys(p.Order); err != nil {
		return fmt.Errorf("peer_fallback: %w", err)
	}
	if p.ShrinkageKPtr != nil {
		if !IsFinite(*p.ShrinkageKPtr) || *p.ShrinkageKPtr < 0.0 {
			return fmt.Errorf("peer_fallback shrinkage_k must be finite and >= 0")
		}
	} else if p.ShrinkageK != 0 && (!IsFinite(p.ShrinkageK) || p.ShrinkageK < 0.0) {
		return fmt.Errorf("peer_fallback shrinkage_k must be finite and >= 0")
	}
	if p.PeerBlendWeightPtr != nil {
		if !IsFinite(*p.PeerBlendWeightPtr) || *p.PeerBlendWeightPtr < 0.0 || *p.PeerBlendWeightPtr > 1.0 {
			return fmt.Errorf("peer_fallback peer_blend_weight must be finite and in [0.0, 1.0]")
		}
	} else if !IsFinite(p.PeerBlendWeight) || p.PeerBlendWeight < 0.0 || p.PeerBlendWeight > 1.0 {
		return fmt.Errorf("peer_fallback peer_blend_weight must be finite and in [0.0, 1.0]")
	}
	switch p.Mode {
	case "", PeerColdOnly, PeerAlwaysBlend, PeerDualMax:
	default:
		return fmt.Errorf("invalid peer_fallback mode %q", p.Mode)
	}
	return nil
}

// ModelSpec defines a behavioral model's feature schemas, score aggregation, UpdateGate, and PeerFallback.
type ModelSpec struct {
	Name                  string                 `json:"name,omitempty"`
	StrictSchema          bool                   `json:"strict_schema,omitempty"`
	Features              map[string]FeatureSpec `json:"features,omitempty"`
	Aggregation           ScoreAggregation       `json:"aggregation,omitempty"`
	ElevatedThreshold     *float64               `json:"elevated_threshold,omitempty"`
	BoostPerExtraElevated *float64               `json:"boost_per_extra_elevated,omitempty"`
	SoftMaxTemp           *float64               `json:"softmax_temp,omitempty"`
	UnknownEntityScore    *float64               `json:"unknown_entity_score,omitempty"`
	UpdateGate            *UpdateGateSpec        `json:"update_gate,omitempty"`
	PeerFallback          *PeerFallbackSpec      `json:"peer_fallback,omitempty"`
}

// EffectiveAggregation returns the model's ScoreAggregation (defaults to AggMaxWithBoost, matching ModelKV Rust).
func (m ModelSpec) EffectiveAggregation() ScoreAggregation {
	if m.Aggregation == "" {
		return AggMaxWithBoost
	}
	return m.Aggregation
}

// EffectiveElevatedThreshold returns the model-level elevated threshold (defaults to 0.50).
func (m ModelSpec) EffectiveElevatedThreshold() float64 {
	if m.ElevatedThreshold != nil {
		return *m.ElevatedThreshold
	}
	return DefaultElevatedThreshold
}

// EffectiveBoostPerExtraElevated returns the MaxWithBoost per-extra-elevated boost (defaults to 0.08).
func (m ModelSpec) EffectiveBoostPerExtraElevated() float64 {
	if m.BoostPerExtraElevated != nil {
		return *m.BoostPerExtraElevated
	}
	return DefaultBoostPerExtraElevated
}

// EffectiveSoftMaxTemp returns the SoftMax aggregation temperature (defaults to 0.20).
func (m ModelSpec) EffectiveSoftMaxTemp() float64 {
	if m.SoftMaxTemp != nil && IsFinite(*m.SoftMaxTemp) && *m.SoftMaxTemp > 0.0 {
		return *m.SoftMaxTemp
	}
	return DefaultSoftMaxTemp
}

// EffectiveUnknownEntityScore returns the anomaly score assigned to unknown/missing features (defaults to 0.65).
func (m ModelSpec) EffectiveUnknownEntityScore() float64 {
	if m.UnknownEntityScore != nil {
		return *m.UnknownEntityScore
	}
	return DefaultUnknownEntityScore
}

// SpecFor returns the FeatureSpec for fname if declared.
func (m ModelSpec) SpecFor(fname string) (FeatureSpec, bool) {
	if m.Features == nil {
		return FeatureSpec{}, false
	}
	fs, ok := m.Features[fname]
	return fs, ok
}

// MinSamplesFor returns the declared min_samples for fname, or nil if unspecified.
func (m ModelSpec) MinSamplesFor(fname string) *uint64 {
	if fs, ok := m.SpecFor(fname); ok {
		return fs.MinSamples
	}
	return nil
}

// GateBehaviorFor returns the GateBehavior for fname (defaults to GateNormal).
func (m ModelSpec) GateBehaviorFor(fname string) GateBehavior {
	if fs, ok := m.SpecFor(fname); ok {
		return fs.EffectiveGateBehavior()
	}
	return GateNormal
}

// Validate validates the entire ModelSpec.
func (m ModelSpec) Validate() error {
	if len(m.Features) > MaxFeaturesPerEntity {
		return fmt.Errorf("model declares %d features, exceeding max %d", len(m.Features), MaxFeaturesPerEntity)
	}
	for fname, fs := range m.Features {
		if err := validateFeatureName(fname); err != nil {
			return err
		}
		if err := fs.Validate(fname); err != nil {
			return err
		}
	}
	switch m.Aggregation {
	case "", AggMax, AggMaxWithBoost, AggWeightedMean, AggSoftMax:
	default:
		return fmt.Errorf("invalid aggregation %q", m.Aggregation)
	}
	if m.ElevatedThreshold != nil && (!IsFinite(*m.ElevatedThreshold) || *m.ElevatedThreshold <= 0.0 || *m.ElevatedThreshold >= 1.0) {
		return fmt.Errorf("elevated_threshold must be finite and in (0.0, 1.0)")
	}
	if m.BoostPerExtraElevated != nil && (!IsFinite(*m.BoostPerExtraElevated) || *m.BoostPerExtraElevated < 0.0 || *m.BoostPerExtraElevated > 0.5) {
		return fmt.Errorf("boost_per_extra_elevated must be finite and in [0.0, 0.5]")
	}
	if m.SoftMaxTemp != nil && (!IsFinite(*m.SoftMaxTemp) || *m.SoftMaxTemp <= 0.0) {
		return fmt.Errorf("softmax_temp must be finite and > 0")
	}
	if m.UnknownEntityScore != nil && (!IsFinite(*m.UnknownEntityScore) || *m.UnknownEntityScore < 0.0 || *m.UnknownEntityScore > 1.0) {
		return fmt.Errorf("unknown_entity_score must be finite and in [0.0, 1.0]")
	}
	if err := m.UpdateGate.Validate(); err != nil {
		return err
	}
	if err := m.PeerFallback.Validate(); err != nil {
		return err
	}
	return nil
}

// FeatureManifestEntry stores O(1) metadata for an entity's feature without requiring full decode
// (enabling CE-1 / CE-28 / CE-30 UpdateGate checks on partially loaded entities).
type FeatureManifestEntry struct {
	Type        PrimitiveType `json:"type"`
	SampleCount uint64        `json:"sample_count"`
	Maturity    Maturity      `json:"maturity"`
}

// EntityMeta holds O(1) entity metadata and a per-feature manifest for fail-closed UpdateGate checks.
type EntityMeta struct {
	EntityKey           string                          `json:"entity_key"`
	IsRollup            bool                            `json:"is_rollup,omitempty"`
	PeerGroupKey        string                          `json:"peer_group_key,omitempty"`
	Version             int64                           `json:"version"`
	NonColdFeatureCount int                             `json:"non_cold_feature_count"`
	FeatureManifest     map[string]FeatureManifestEntry `json:"feature_manifest,omitempty"`
	FirstSeenMS         int64                           `json:"first_seen_ms"`
	LastSeenMS          int64                           `json:"last_seen_ms"`
	UpdatedAtMS         int64                           `json:"updated_at_ms"`
}

// Clone deep-copies EntityMeta.
func (m *EntityMeta) Clone() *EntityMeta {
	if m == nil {
		return nil
	}
	cp := *m
	if m.FeatureManifest != nil {
		cp.FeatureManifest = make(map[string]FeatureManifestEntry, len(m.FeatureManifest))
		for k, v := range m.FeatureManifest {
			cp.FeatureManifest[k] = v
		}
	}
	return &cp
}

// EntityState is the in-memory container for an entity's metadata and loaded primitive states.
type EntityState struct {
	Meta     *EntityMeta             `json:"meta"`
	Features map[string]FeatureState `json:"features"`
}

// NewEntityState constructs an empty EntityState for entityKey.
func NewEntityState(entityKey string) *EntityState {
	return &EntityState{
		Meta: &EntityMeta{
			EntityKey:       entityKey,
			FeatureManifest: make(map[string]FeatureManifestEntry),
		},
		Features: make(map[string]FeatureState),
	}
}

// Clone deep-copies an EntityState and all contained FeatureStates.
func (e *EntityState) Clone() *EntityState {
	if e == nil {
		return nil
	}
	cp := &EntityState{
		Meta:     e.Meta.Clone(),
		Features: make(map[string]FeatureState, len(e.Features)),
	}
	for k, v := range e.Features {
		if v != nil {
			cp.Features[k] = v.Clone()
		}
	}
	return cp
}

// SyncMeta updates Meta.FeatureManifest and Meta.NonColdFeatureCount from loaded Features,
// preserving manifest entries for unloaded features while removing deleted features via RemoveFeature.
func (e *EntityState) SyncMeta(spec ModelSpec) {
	if e == nil {
		return
	}
	if e.Meta == nil {
		e.Meta = &EntityMeta{}
	}
	if e.Meta.FeatureManifest == nil {
		e.Meta.FeatureManifest = make(map[string]FeatureManifestEntry, len(e.Features))
	}
	for fname, st := range e.Features {
		if st == nil {
			delete(e.Meta.FeatureManifest, fname)
			continue
		}
		sc := st.SampleCount()
		mat := MaturityFromSamples(sc, spec.MinSamplesFor(fname))
		e.Meta.FeatureManifest[fname] = FeatureManifestEntry{
			Type:        st.Type(),
			SampleCount: sc,
			Maturity:    mat,
		}
	}
	nonCold := 0
	for fname, entry := range e.Meta.FeatureManifest {
		mat := MaturityFromSamples(entry.SampleCount, spec.MinSamplesFor(fname))
		if entry.Maturity.Rank() > mat.Rank() {
			mat = entry.Maturity
		}
		entry.Maturity = mat
		e.Meta.FeatureManifest[fname] = entry
		if mat.Rank() > MaturityCold.Rank() {
			nonCold++
		}
	}
	e.Meta.NonColdFeatureCount = nonCold
}

// ProbeFeatureMaturity resolves a feature's sample count and maturity in O(1),
// checking loaded Features first and falling back to Meta.FeatureManifest (CE-30).
func (e *EntityState) ProbeFeatureMaturity(fname string, spec ModelSpec) (samples uint64, maturity Maturity, exists bool) {
	if e == nil {
		return 0, MaturityCold, false
	}
	if st, ok := e.Features[fname]; ok && st != nil {
		sc := st.SampleCount()
		return sc, MaturityFromSamples(sc, spec.MinSamplesFor(fname)), true
	}
	if e.Meta != nil {
		if entry, ok := e.Meta.FeatureManifest[fname]; ok {
			mat := MaturityFromSamples(entry.SampleCount, spec.MinSamplesFor(fname))
			if entry.Maturity.Rank() > mat.Rank() {
				mat = entry.Maturity
			}
			return entry.SampleCount, mat, true
		}
	}
	return 0, MaturityCold, false
}

// AnyNonCold reports in O(1) whether ANY feature on the entity (loaded or manifest-only)
// has maturity > Cold (CE-1, CE-28).
func (e *EntityState) AnyNonCold(spec ModelSpec) bool {
	if e == nil {
		return false
	}
	if e.Meta != nil && e.Meta.NonColdFeatureCount > 0 {
		return true
	}
	for fname, st := range e.Features {
		if st != nil && MaturityFromSamples(st.SampleCount(), spec.MinSamplesFor(fname)).Rank() > MaturityCold.Rank() {
			return true
		}
	}
	if e.Meta != nil {
		for fname, entry := range e.Meta.FeatureManifest {
			mat := MaturityFromSamples(entry.SampleCount, spec.MinSamplesFor(fname))
			if entry.Maturity.Rank() > mat.Rank() {
				mat = entry.Maturity
			}
			if mat.Rank() > MaturityCold.Rank() {
				return true
			}
		}
	}
	return false
}

// isManifestUnloaded reports whether fname is present in Meta.FeatureManifest
// while absent (or nil) in loaded Features.
func (e *EntityState) isManifestUnloaded(fname string) bool {
	if e == nil || e.Meta == nil || len(e.Meta.FeatureManifest) == 0 {
		return false
	}
	if _, inManifest := e.Meta.FeatureManifest[fname]; !inManifest {
		return false
	}
	if e.Features != nil {
		if st, ok := e.Features[fname]; ok && st != nil {
			return false
		}
	}
	return true
}

// TotalFeatureCount returns the total number of distinct features across loaded Features and FeatureManifest.
func (e *EntityState) TotalFeatureCount() int {
	if e == nil {
		return 0
	}
	if e.Meta == nil || len(e.Meta.FeatureManifest) == 0 {
		return len(e.Features)
	}
	count := len(e.Meta.FeatureManifest)
	for fname := range e.Features {
		if _, ok := e.Meta.FeatureManifest[fname]; !ok {
			count++
		}
	}
	return count
}

// EstimatedBytes returns the approximate serialized/memory byte size of the entity.
func (e *EntityState) EstimatedBytes() int {
	if e == nil {
		return 0
	}
	total := 256
	if e.Meta != nil {
		total += len(e.Meta.EntityKey) + len(e.Meta.PeerGroupKey) + len(e.Meta.FeatureManifest)*48
	}
	for fname, st := range e.Features {
		if st != nil {
			total += len(fname) + 32 + st.EstimatedBytes()
		}
	}
	return total
}

// Validate validates all loaded features and enforces the 256 KiB per-entity quota.
func (e *EntityState) Validate() error {
	if e == nil {
		return nil
	}
	if e.TotalFeatureCount() > MaxFeaturesPerEntity {
		return fmt.Errorf("entity exceeds maximum of %d features", MaxFeaturesPerEntity)
	}
	for fname, st := range e.Features {
		if st == nil {
			continue
		}
		if err := st.Validate(); err != nil {
			return fmt.Errorf("feature %q: %w", fname, err)
		}
	}
	if e.EstimatedBytes() > MaxEntityBytes {
		return fmt.Errorf("%w: estimated %d bytes > %d", ErrEntityQuotaExceeded, e.EstimatedBytes(), MaxEntityBytes)
	}
	return nil
}

// ObservationKind identifies the value variant of an Observation.
type ObservationKind string

const (
	ObsNumeric       ObservationKind = "numeric"
	ObsNumericBatch  ObservationKind = "numeric_batch"
	ObsCategory      ObservationKind = "category"
	ObsCategoryBatch ObservationKind = "category_batch"
	ObsContextual    ObservationKind = "contextual"
	ObsRate          ObservationKind = "rate"
)

// Observation is a typed feature observation for evaluation.
type Observation struct {
	Kind        ObservationKind `json:"kind"`
	Value       float64         `json:"value,omitempty"`
	BatchValues []float64       `json:"batch_values,omitempty"`
	Category    string          `json:"category,omitempty"`
	BatchItems  []string        `json:"batch_items,omitempty"`
	Context     string          `json:"context,omitempty"`
	Successes   uint64          `json:"successes,omitempty"`
	Trials      uint64          `json:"trials,omitempty"`
}

func NumericObs(v float64) Observation { return Observation{Kind: ObsNumeric, Value: v} }
func NumericBatchObs(values []float64) Observation {
	return Observation{Kind: ObsNumericBatch, BatchValues: values}
}
func CategoryObs(s string) Observation { return Observation{Kind: ObsCategory, Category: s} }
func CategoryBatchObs(items []string) Observation {
	return Observation{Kind: ObsCategoryBatch, BatchItems: items}
}
func ContextualObs(context string, value float64) Observation {
	return Observation{Kind: ObsContextual, Context: context, Value: value}
}
func RateObs(successes, trials uint64) Observation {
	return Observation{Kind: ObsRate, Successes: successes, Trials: trials}
}

// Validate validates observation payload bounds before evaluation.
func (o Observation) Validate() error {
	switch o.Kind {
	case ObsNumeric:
		if !IsFinite(o.Value) {
			return fmt.Errorf("numeric observation must be finite")
		}
		return nil
	case ObsNumericBatch:
		if len(o.BatchValues) == 0 {
			return fmt.Errorf("numeric_batch observation requires at least 1 value")
		}
		if len(o.BatchValues) > MaxBatchObservations {
			return fmt.Errorf("numeric_batch observation length (%d) exceeds maximum %d", len(o.BatchValues), MaxBatchObservations)
		}
		for _, v := range o.BatchValues {
			if !IsFinite(v) {
				return fmt.Errorf("numeric_batch observation values must be finite")
			}
		}
		return nil
	case ObsCategory:
		if len(o.Category) > MaxItemStrLen {
			return fmt.Errorf("category observation length (%d) exceeds maximum %d", len(o.Category), MaxItemStrLen)
		}
		return nil
	case ObsCategoryBatch:
		if len(o.BatchItems) == 0 {
			return fmt.Errorf("category_batch observation requires at least 1 item")
		}
		if len(o.BatchItems) > MaxBatchObservations {
			return fmt.Errorf("category_batch observation length (%d) exceeds maximum %d", len(o.BatchItems), MaxBatchObservations)
		}
		for _, item := range o.BatchItems {
			if len(item) > MaxItemStrLen {
				return fmt.Errorf("category_batch item length (%d) exceeds maximum %d", len(item), MaxItemStrLen)
			}
		}
		return nil
	case ObsContextual:
		if len(o.Context) == 0 || len(o.Context) > MaxContextKeyLen {
			return fmt.Errorf("contextual observation context length (%d) must be in 1..=%d", len(o.Context), MaxContextKeyLen)
		}
		if !IsFinite(o.Value) {
			return fmt.Errorf("contextual observation value must be finite")
		}
		return nil
	case ObsRate:
		if o.Trials == 0 || o.Successes > o.Trials {
			return fmt.Errorf("rate observation requires trials >= 1 and successes <= trials")
		}
		return nil
	default:
		return fmt.Errorf("unknown observation kind %q", o.Kind)
	}
}

// FeatureOpKind identifies a state mutation operation on a feature.
type FeatureOpKind string

const (
	OpObserveNumeric              FeatureOpKind = "observe_numeric"
	OpObserveNumericBatch         FeatureOpKind = "observe_numeric_batch"
	OpUpdateEMA                   FeatureOpKind = "update_ema"
	OpObserveRate                 FeatureOpKind = "observe_rate"
	OpObserveChangePoint          FeatureOpKind = "observe_change_point"
	OpObserveWindow               FeatureOpKind = "observe_window"
	OpObserveRollingDistinct      FeatureOpKind = "observe_rolling_distinct"
	OpObserveRollingDistinctBatch FeatureOpKind = "observe_rolling_distinct_batch"
	OpObserveHLL                  FeatureOpKind = "observe_hll"
	OpObserveHLLBatch             FeatureOpKind = "observe_hll_batch"
	OpObservePeriodic             FeatureOpKind = "observe_periodic"
	OpObserveCategory             FeatureOpKind = "observe_category"
	OpObserveContextualNumeric    FeatureOpKind = "observe_contextual_numeric"
	OpObserveQuantile             FeatureOpKind = "observe_quantile"
	OpObserveQuantileBatch        FeatureOpKind = "observe_quantile_batch"
	OpMergeState                  FeatureOpKind = "merge_state"
	OpReset                       FeatureOpKind = "reset"
)

// FeatureOp describes a mutation to apply to a single feature state.
type FeatureOp struct {
	Kind FeatureOpKind `json:"op"`

	Value             float64   `json:"value,omitempty"`
	Values            []float64 `json:"values,omitempty"`
	ClampSigma        *float64  `json:"clamp_sigma,omitempty"`
	DecayHalfLifeSecs *float64  `json:"decay_half_life_secs,omitempty"`
	HalfLifeSecs      *float64  `json:"half_life_secs,omitempty"`

	BatchCount uint64  `json:"batch_count,omitempty"`
	BatchMean  float64 `json:"batch_mean,omitempty"`
	BatchM2    float64 `json:"batch_m2,omitempty"`
	BatchMin   float64 `json:"batch_min,omitempty"`
	BatchMax   float64 `json:"batch_max,omitempty"`
	BatchLast  float64 `json:"batch_last,omitempty"`

	Successes  uint64   `json:"successes,omitempty"`
	Trials     uint64   `json:"trials,omitempty"`
	PriorAlpha *float64 `json:"prior_alpha,omitempty"`
	PriorBeta  *float64 `json:"prior_beta,omitempty"`

	DriftK     *float64 `json:"drift_k,omitempty"`
	ThresholdH *float64 `json:"threshold_h,omitempty"`
	AutoReset  *bool    `json:"auto_reset,omitempty"`

	BucketSecs        *uint64  `json:"bucket_secs,omitempty"`
	NumBuckets        *int     `json:"num_buckets,omitempty"`
	Item              string   `json:"item,omitempty"`
	Items             []string `json:"items,omitempty"`
	ExactThreshold    *int     `json:"exact_threshold,omitempty"`
	Precision         *uint8   `json:"precision,omitempty"`
	HistoryClampSigma *float64 `json:"history_clamp_sigma,omitempty"`

	Cycle        PeriodicCycle `json:"cycle,omitempty"`
	TzOffsetMins *int32        `json:"tz_offset_mins,omitempty"`

	Key           string  `json:"key,omitempty"`
	Count         *uint64 `json:"count,omitempty"`
	MaxEntries    *int    `json:"max_entries,omitempty"`
	SubkeyTTLSecs *uint64 `json:"subkey_ttl_secs,omitempty"`

	Context      string `json:"context,omitempty"`
	MaxContexts  *int   `json:"max_contexts,omitempty"`
	MaxCentroids *int   `json:"max_centroids,omitempty"`

	State FeatureState `json:"-"`
}

func ObserveNumericOp(v float64) FeatureOp {
	return FeatureOp{Kind: OpObserveNumeric, Value: v}
}

func UpdateEMAOp(v float64) FeatureOp {
	return FeatureOp{Kind: OpUpdateEMA, Value: v}
}

func ObserveRateOp(successes, trials uint64) FeatureOp {
	return FeatureOp{Kind: OpObserveRate, Successes: successes, Trials: trials}
}

func ObserveChangePointOp(v float64) FeatureOp {
	return FeatureOp{Kind: OpObserveChangePoint, Value: v}
}

func ObserveWindowOp(v float64) FeatureOp {
	return FeatureOp{Kind: OpObserveWindow, Value: v}
}

func ObserveRollingDistinctOp(item string) FeatureOp {
	return FeatureOp{Kind: OpObserveRollingDistinct, Item: item}
}

func ObserveRollingDistinctBatchOp(items []string) FeatureOp {
	return FeatureOp{Kind: OpObserveRollingDistinctBatch, Items: items}
}

func ObserveHLLOp(item string) FeatureOp {
	return FeatureOp{Kind: OpObserveHLL, Item: item}
}

func ObserveHLLBatchOp(items []string) FeatureOp {
	return FeatureOp{Kind: OpObserveHLLBatch, Items: items}
}

func ObservePeriodicOp(v float64) FeatureOp {
	return FeatureOp{Kind: OpObservePeriodic, Value: v}
}

func ObserveCategoryOp(key string, count uint64) FeatureOp {
	return FeatureOp{Kind: OpObserveCategory, Key: key, Count: &count}
}

func ObserveContextualNumericOp(context string, value float64) FeatureOp {
	return FeatureOp{Kind: OpObserveContextualNumeric, Context: context, Value: value}
}

func ObserveQuantileOp(v float64) FeatureOp {
	return FeatureOp{Kind: OpObserveQuantile, Value: v}
}

func ObserveQuantileBatchOp(values []float64) FeatureOp {
	return FeatureOp{Kind: OpObserveQuantileBatch, Values: values}
}

func MergeStateOp(st FeatureState) FeatureOp {
	return FeatureOp{Kind: OpMergeState, State: st}
}

func ResetOp() FeatureOp {
	return FeatureOp{Kind: OpReset}
}

// TargetType returns the PrimitiveType targeted by this op, or ("", false) for OpReset.
func (op FeatureOp) TargetType() (PrimitiveType, bool) {
	switch op.Kind {
	case OpObserveNumeric, OpObserveNumericBatch:
		return PrimitiveNumericStats, true
	case OpUpdateEMA:
		return PrimitiveEMA, true
	case OpObserveRate:
		return PrimitiveRateStats, true
	case OpObserveChangePoint:
		return PrimitiveChangePoint, true
	case OpObserveWindow:
		return PrimitiveRollingWindow, true
	case OpObserveRollingDistinct, OpObserveRollingDistinctBatch:
		return PrimitiveRollingDistinct, true
	case OpObserveHLL, OpObserveHLLBatch:
		return PrimitiveHyperLogLog, true
	case OpObservePeriodic:
		return PrimitivePeriodicProfile, true
	case OpObserveCategory:
		return PrimitiveCategoryFreq, true
	case OpObserveContextualNumeric:
		return PrimitiveContextualNumeric, true
	case OpObserveQuantile, OpObserveQuantileBatch:
		return PrimitiveQuantile, true
	case OpMergeState:
		if op.State != nil {
			return op.State.Type(), true
		}
		return "", false
	default:
		return "", false
	}
}

// NewStateForSpec constructs a fresh empty validated FeatureState matching fs.
func NewStateForSpec(fs FeatureSpec) (FeatureState, error) {
	if err := fs.Validate(string(fs.Type)); err != nil {
		return nil, err
	}
	switch fs.Type {
	case PrimitiveNumericStats:
		return NewNumericStatsState(fs.DecayHalfLifeSecs)
	case PrimitiveEMA:
		hl := DefaultEMAHalfLifeSecs
		if fs.HalfLifeSecs != nil {
			hl = *fs.HalfLifeSecs
		} else if fs.DecayHalfLifeSecs != nil {
			hl = *fs.DecayHalfLifeSecs
		}
		return NewEmptyEmaState(hl)
	case PrimitiveRateStats:
		return NewRateStatsState(fs.PriorAlpha, fs.PriorBeta, fs.DecayHalfLifeSecs)
	case PrimitiveChangePoint:
		dk := DefaultCusumDriftK
		if fs.DriftK != nil {
			dk = *fs.DriftK
		}
		th := DefaultCusumThresholdH
		if fs.ThresholdH != nil {
			th = *fs.ThresholdH
		}
		ar := false
		if fs.AutoReset != nil {
			ar = *fs.AutoReset
		}
		return NewChangePointState(dk, th, ar)
	case PrimitiveRollingWindow:
		bs := DefaultWindowBucketSecs
		if fs.BucketSecs != nil {
			bs = *fs.BucketSecs
		}
		nb := DefaultWindowNumBuckets
		if fs.NumBuckets != nil {
			nb = *fs.NumBuckets
		}
		return NewRollingWindowState(bs, nb)
	case PrimitiveRollingDistinct:
		bs := DefaultDistinctBucketSecs
		if fs.BucketSecs != nil {
			bs = *fs.BucketSecs
		}
		nb := DefaultDistinctNumBuckets
		if fs.NumBuckets != nil {
			nb = *fs.NumBuckets
		}
		et := DefaultDistinctExactThreshold
		if fs.ExactThreshold != nil {
			et = *fs.ExactThreshold
		}
		p := DefaultDistinctPrecision
		if fs.Precision != nil {
			p = *fs.Precision
		}
		cs := fs.HistoryClampSigma
		if cs == nil {
			d := DefaultHistoryClampSigma
			cs = &d
		}
		return NewRollingDistinctState(bs, nb, et, p, cs)
	case PrimitiveHyperLogLog:
		p := DefaultHLLPrecision
		if fs.Precision != nil {
			p = *fs.Precision
		}
		return NewHyperLogLogState(p)
	case PrimitivePeriodicProfile:
		cycle := fs.Cycle
		if cycle == "" {
			cycle = CycleHourly24
		}
		tz := DefaultTzOffsetMins
		if fs.TzOffsetMins != nil {
			tz = *fs.TzOffsetMins
		}
		return NewPeriodicProfileStateWithDecay(cycle, tz, fs.DecayHalfLifeSecs)
	case PrimitiveCategoryFreq:
		maxE := DefaultMaxCategoryEntries
		if fs.MaxEntries != nil {
			maxE = *fs.MaxEntries
		}
		return NewCategoryFreqState(maxE, fs.SubkeyTTLSecs, fs.DecayHalfLifeSecs)
	case PrimitiveContextualNumeric:
		mc := DefaultMaxContexts
		if fs.MaxContexts != nil {
			mc = *fs.MaxContexts
		}
		return NewContextualNumericState(mc, fs.ClampSigma, fs.DecayHalfLifeSecs)
	case PrimitiveQuantile:
		mc := DefaultMaxCentroids
		if fs.MaxCentroids != nil {
			mc = *fs.MaxCentroids
		}
		return NewQuantileState(mc)
	default:
		return nil, fmt.Errorf("unknown primitive type %q", fs.Type)
	}
}

// FeatureState is the common interface implemented by all 7 Wave-1 primitives.
type FeatureState interface {
	Type() PrimitiveType
	SampleCount() uint64
	MinScorableSamples() uint64
	IsScorable(evalTSMS int64) bool
	Validate() error
	Clone() FeatureState
	Merge(other FeatureState) error
	Evaluate(feature string, obs Observation, evalTSMS int64, minSamples *uint64, dir ScoreDirection) (*FeatureEval, error)
	EstimatedBytes() int
}

// FeatureEval is the evaluation outcome of a single feature.
type FeatureEval struct {
	Feature          string         `json:"feature"`
	PrimitiveType    PrimitiveType  `json:"primitive_type"`
	Status           string         `json:"status"` // "ok" | "cold" | "missing" | "incompatible"
	Maturity         Maturity       `json:"maturity"`
	EffectiveSamples uint64         `json:"effective_samples"`
	Score            float64        `json:"score"`
	Severity         string         `json:"severity"`
	Reasons          []string       `json:"reasons,omitempty"`
	Metrics          map[string]any `json:"metrics,omitempty"`
	Unscorable       bool           `json:"unscorable"`
	InGate           bool           `json:"in_gate"`
}

// EvalResult is the complete evaluation (and optional update/gating) result for an entity.
type EvalResult struct {
	EntityKey         string                  `json:"entity_key"`
	Status            string                  `json:"status"` // "ok" | "cold" | "incompatible"
	Score             float64                 `json:"score"`
	GateScore         *float64                `json:"gate_score,omitempty"`
	Severity          string                  `json:"severity"`
	Maturity          Maturity                `json:"maturity"`
	IsUnknown         bool                    `json:"is_unknown"`
	Gated             bool                    `json:"gated"`
	Learning          string                  `json:"learning"` // "applied" | "blocked" | "window_only" | "skipped"
	WindowOnly        bool                    `json:"window_only"`
	FallbackUsed      string                  `json:"fallback_used,omitempty"`
	Reasons           []string                `json:"reasons,omitempty"`
	MissingFeatures   []string                `json:"missing_features,omitempty"`
	InGateScoredCount int                     `json:"in_gate_scored_count"`
	Features          map[string]*FeatureEval `json:"features,omitempty"`
	Metrics           map[string]any          `json:"metrics,omitempty"`
}

// FeatureDrift reports per-feature distribution drift metrics.
type FeatureDrift struct {
	FeatureName   string         `json:"feature_name"`
	PrimitiveType string         `json:"primitive_type"`
	DriftScore    float64        `json:"drift_score"`
	Status        string         `json:"status"` // "stable" | "moderate_drift" | "significant_drift" | "insufficient_samples" | "incompatible"
	PSI           *float64       `json:"psi,omitempty"`
	JSD           *float64       `json:"jsd,omitempty"`
	Wasserstein1  *float64       `json:"wasserstein_1,omitempty"`
	Metrics       map[string]any `json:"metrics,omitempty"`
}

// DriftResult aggregates population/entity drift across features.
type DriftResult struct {
	Status            string                   `json:"status"` // "stable" | "moderate_drift" | "significant_drift" | "incompatible"
	OverallDriftScore float64                  `json:"overall_drift_score"`
	Features          map[string]*FeatureDrift `json:"features"`
	IncompatibleCount int                      `json:"incompatible_count,omitempty"`
}

// refreshDerivedCaches recomputes cached derived statistics from canonical raw state fields
// after deserialization or external state import so tampered caches cannot skew scoring.
func refreshDerivedCaches(st FeatureState) {
	switch s := st.(type) {
	case *NumericStatsState:
		if s.DecayHalfLifeSecs == nil {
			s.StdDev = SampleStdDev(s.M2, s.Count)
		} else if s.Count < 2 {
			s.StdDev = 0.0
		} else if s.WeightCorrection > 0.0 && s.EffectiveWeight > 0.0 {
			s.StdDev = StdDevFromM2(s.M2, s.EffectiveWeight*s.WeightCorrection)
		} else if s.StdDev == 0.0 && s.M2 > 0.0 && s.EffectiveWeight > 0.0 {
			s.StdDev = StdDevFromM2(s.M2, s.EffectiveWeight*s.resolvedWeightCorrection())
		}
	case *ChangePointState:
		s.StdDev = SampleStdDev(s.M2, s.Count)
	case *RateStatsState:
		s.RefreshCached()
	case *RollingDistinctState:
		for _, b := range s.Buckets {
			if b != nil && b.Mode == BucketModeDense {
				b.recomputeDenseCardinality(s.Precision)
			}
		}
		s.refreshCachedSummaries()
	case *RollingWindowState:
		s.WindowCount, s.WindowSum, _ = s.ActiveTotals(s.LastTSMS)
	case *EmaState:
		if IsFinite(s.Variance) && s.Variance >= 0.0 {
			s.StdDev = math.Sqrt(s.Variance)
		}
	case *HyperLogLogState:
		s.FinalizeMerge()
	case *ContextualNumericState:
		refreshDerivedCaches(&s.Global)
		for _, ctxSt := range s.Contexts {
			if ctxSt != nil {
				refreshDerivedCaches(ctxSt)
			}
		}
	case *QuantileState:
		s.RestoreCountWeights()
		s.RefreshCachedQuantiles()
	}
}

// EncodeFeature serializes a FeatureState to JSON with an optional gzip envelope,
// strictly enforcing both MaxDecompressedFeatureBytes (512 KiB) and MaxFeatureBytes (64 KiB).
func EncodeFeature(st FeatureState) ([]byte, error) {
	if st == nil {
		return nil, fmt.Errorf("cannot encode nil FeatureState")
	}
	if err := st.Validate(); err != nil {
		return nil, fmt.Errorf("feature validation failed before encode: %w", err)
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return nil, fmt.Errorf("marshal feature %s: %w", st.Type(), err)
	}
	if len(raw) > MaxDecompressedFeatureBytes {
		return nil, fmt.Errorf("%w: raw JSON=%d bytes > max decompressed %d", ErrFeatureQuotaExceeded, len(raw), MaxDecompressedFeatureBytes)
	}
	if len(raw) <= MaxFeatureBytes {
		return raw, nil
	}
	// Try gzip envelope when raw JSON exceeds 64 KiB; magic bytes 0x1f 0x8b distinguish it from JSON '{'.
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(raw); err != nil {
		_ = gw.Close()
		return nil, fmt.Errorf("gzip feature %s: %w", st.Type(), err)
	}
	if err := gw.Close(); err != nil {
		return nil, fmt.Errorf("close gzip feature %s: %w", st.Type(), err)
	}
	compressed := buf.Bytes()
	if len(compressed) > MaxFeatureBytes {
		return nil, fmt.Errorf("%w: raw=%d bytes, gzip=%d bytes > %d", ErrFeatureQuotaExceeded, len(raw), len(compressed), MaxFeatureBytes)
	}
	return compressed, nil
}

// DecodeFeature deserializes a FeatureState from JSON or a gzip envelope, validating
// size limits, object framing, and all structural/numerical invariants, and refreshing
// derived caches before returning.
func DecodeFeature(pt PrimitiveType, raw []byte) (FeatureState, error) {
	if !pt.Valid() {
		return nil, fmt.Errorf("unknown primitive type %q", pt)
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("empty feature payload for %s", pt)
	}
	if len(raw) > MaxFeatureBytes {
		return nil, fmt.Errorf("%w: payload=%d bytes > %d", ErrFeatureQuotaExceeded, len(raw), MaxFeatureBytes)
	}
	payload := raw
	if len(raw) >= 2 && raw[0] == 0x1f && raw[1] == 0x8b {
		gr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("open gzip feature %s: %w", pt, err)
		}
		defer gr.Close()
		limited := io.LimitReader(gr, MaxDecompressedFeatureBytes+1)
		unpacked, err := io.ReadAll(limited)
		if err != nil {
			return nil, fmt.Errorf("decompress feature %s: %w", pt, err)
		}
		if len(unpacked) > MaxDecompressedFeatureBytes {
			return nil, fmt.Errorf("%w: decompressed feature exceeds %d bytes", ErrFeatureQuotaExceeded, MaxDecompressedFeatureBytes)
		}
		payload = unpacked
	}
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, fmt.Errorf("decoded feature %s payload must be a JSON object", pt)
	}

	var st FeatureState
	switch pt {
	case PrimitiveNumericStats:
		s := &NumericStatsState{}
		if err := json.Unmarshal(trimmed, s); err != nil {
			return nil, err
		}
		st = s
	case PrimitiveRateStats:
		s := &RateStatsState{}
		if err := json.Unmarshal(trimmed, s); err != nil {
			return nil, err
		}
		st = s
	case PrimitiveChangePoint:
		s := &ChangePointState{}
		if err := json.Unmarshal(trimmed, s); err != nil {
			return nil, err
		}
		st = s
	case PrimitiveRollingWindow:
		s := &RollingWindowState{}
		if err := json.Unmarshal(trimmed, s); err != nil {
			return nil, err
		}
		st = s
	case PrimitiveRollingDistinct:
		s := &RollingDistinctState{}
		if err := json.Unmarshal(trimmed, s); err != nil {
			return nil, err
		}
		st = s
	case PrimitivePeriodicProfile:
		s := &PeriodicProfileState{}
		if err := json.Unmarshal(trimmed, s); err != nil {
			return nil, err
		}
		st = s
	case PrimitiveCategoryFreq:
		s := &CategoryFreqState{}
		if err := json.Unmarshal(trimmed, s); err != nil {
			return nil, err
		}
		st = s
	case PrimitiveEMA:
		s := &EmaState{}
		if err := json.Unmarshal(trimmed, s); err != nil {
			return nil, err
		}
		st = s
	case PrimitiveHyperLogLog:
		s := &HyperLogLogState{}
		if err := json.Unmarshal(trimmed, s); err != nil {
			return nil, err
		}
		st = s
	case PrimitiveContextualNumeric:
		s := &ContextualNumericState{}
		if err := json.Unmarshal(trimmed, s); err != nil {
			return nil, err
		}
		st = s
	case PrimitiveQuantile:
		s := &QuantileState{}
		if err := json.Unmarshal(trimmed, s); err != nil {
			return nil, err
		}
		st = s
	}
	if err := st.Validate(); err != nil {
		return nil, fmt.Errorf("decoded feature %s failed validation: %w", pt, err)
	}
	refreshDerivedCaches(st)
	return st, nil
}
