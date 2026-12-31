// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package session

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/contract"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/modeling"
)

// BuildModelSpec converts a declarative contract.ModelSpec into a validated modeling.ModelSpec
// using the current time as the timezone reference.
func BuildModelSpec(name string, cm contract.ModelSpec) (modeling.ModelSpec, error) {
	return BuildModelSpecWithTime(name, cm, time.Now().UnixMilli())
}

// BuildModelSpecWithTime converts a declarative contract.ModelSpec into a validated
// modeling.ModelSpec, computing any named timezone offsets at refTimeMS (DST-aware).
func BuildModelSpecWithTime(name string, cm contract.ModelSpec, refTimeMS int64) (modeling.ModelSpec, error) {
	ms := modeling.ModelSpec{
		Name:         name,
		StrictSchema: cm.StrictSchema,
		Features:     make(map[string]modeling.FeatureSpec, len(cm.Features)),
	}
	for fname, cf := range cm.Features {
		fs, err := convertFeatureSpec(cf, refTimeMS)
		if err != nil {
			return modeling.ModelSpec{}, fmt.Errorf("model %q feature %q: %w", name, fname, err)
		}
		ms.Features[fname] = fs
	}
	if cm.Gate != nil {
		maxScore := 0.75
		if cm.Gate.MaxAnomalyScore != nil {
			maxScore = *cm.Gate.MaxAnomalyScore
		}
		ms.UpdateGate = &modeling.UpdateGateSpec{
			MaxAnomalyScore: maxScore,
			ColdBypass:      cm.Gate.ColdBypass,
		}
	}
	if cm.Fallback != nil {
		fb := &modeling.PeerFallbackSpec{
			Order:                append([]string(nil), cm.Fallback.Order...),
			ShrinkageK:           cm.Fallback.ShrinkageK,
			MinPeerSamples:       cm.Fallback.MinPeerSamples,
			PeerBlendWeight:      cm.Fallback.PeerBlendWeight,
			Mode:                 modeling.PeerCompareMode(cm.Fallback.Mode),
			ExcludeCurrentEntity: cm.Fallback.ExcludeCurrentEntity,
		}
		if len(fb.Order) == 0 && cm.Fallback.PeerGroup != "" {
			fb.Order = append(fb.Order, cm.Fallback.PeerGroup)
		}
		if cm.Fallback.TenantBaseline {
			fb.Order = append(fb.Order, "global")
		}
		ms.PeerFallback = fb
	}
	if err := ms.Validate(); err != nil {
		return modeling.ModelSpec{}, fmt.Errorf("validate model %q: %w", name, err)
	}
	return ms, nil
}

func convertFeatureSpec(cf contract.FeatureSpec, refTimeMS int64) (modeling.FeatureSpec, error) {
	if cf.Buckets > 0 && cf.NumBuckets > 0 && cf.Buckets != cf.NumBuckets {
		return modeling.FeatureSpec{}, fmt.Errorf("conflicting buckets (%d) and num_buckets (%d)", cf.Buckets, cf.NumBuckets)
	}
	if cf.Exact > 0 && cf.ExactThreshold > 0 && cf.Exact != cf.ExactThreshold {
		return modeling.FeatureSpec{}, fmt.Errorf("conflicting exact (%d) and exact_threshold (%d)", cf.Exact, cf.ExactThreshold)
	}
	if cf.P > 0 && cf.Precision > 0 && cf.P != cf.Precision {
		return modeling.FeatureSpec{}, fmt.Errorf("conflicting p (%d) and precision (%d)", cf.P, cf.Precision)
	}
	if cf.MaxCategories > 0 && cf.MaxEntries > 0 && cf.MaxCategories != cf.MaxEntries {
		return modeling.FeatureSpec{}, fmt.Errorf("conflicting max_categories (%d) and max_entries (%d)", cf.MaxCategories, cf.MaxEntries)
	}

	fs := modeling.FeatureSpec{
		Type:         modeling.PrimitiveType(cf.Type),
		Direction:    modeling.ScoreDirection(cf.Direction),
		GateBehavior: modeling.GateBehavior(cf.GateBehavior),
		Cycle:        modeling.PeriodicCycle(cf.Cycle),
	}
	if cf.MinSamples > 0 {
		fs.MinSamples = modeling.Uint64Ptr(cf.MinSamples)
	}
	if cf.Weight != nil {
		w := *cf.Weight
		fs.Weight = &w
	}
	if cf.ClampSigma != 0 {
		fs.ClampSigma = modeling.Float64Ptr(cf.ClampSigma)
	}
	var parsedHalfLifeSecs *float64
	if cf.HalfLife != "" {
		ms, err := contract.ParseDurationMS(cf.HalfLife)
		if err != nil {
			return fs, err
		}
		secs := float64(ms) / 1000.0
		parsedHalfLifeSecs = &secs
	}
	if parsedHalfLifeSecs != nil && cf.HalfLifeSecs != nil && math.Abs(*parsedHalfLifeSecs-*cf.HalfLifeSecs) > 1e-6 {
		return modeling.FeatureSpec{}, fmt.Errorf("conflicting half_life (%s) and half_life_secs (%v)", cf.HalfLife, *cf.HalfLifeSecs)
	}
	if parsedHalfLifeSecs != nil && cf.DecayHalfLifeSecs != nil && math.Abs(*parsedHalfLifeSecs-*cf.DecayHalfLifeSecs) > 1e-6 {
		return modeling.FeatureSpec{}, fmt.Errorf("conflicting half_life (%s) and decay_half_life_secs (%v)", cf.HalfLife, *cf.DecayHalfLifeSecs)
	}
	if cf.HalfLifeSecs != nil && cf.DecayHalfLifeSecs != nil && math.Abs(*cf.HalfLifeSecs-*cf.DecayHalfLifeSecs) > 1e-6 {
		return modeling.FeatureSpec{}, fmt.Errorf("conflicting half_life_secs (%v) and decay_half_life_secs (%v)", *cf.HalfLifeSecs, *cf.DecayHalfLifeSecs)
	}
	var effHalfLife *float64
	switch {
	case cf.HalfLifeSecs != nil:
		effHalfLife = modeling.Float64Ptr(*cf.HalfLifeSecs)
	case cf.DecayHalfLifeSecs != nil:
		effHalfLife = modeling.Float64Ptr(*cf.DecayHalfLifeSecs)
	case parsedHalfLifeSecs != nil:
		effHalfLife = modeling.Float64Ptr(*parsedHalfLifeSecs)
	}
	if effHalfLife != nil {
		if fs.Type == modeling.PrimitiveEMA {
			fs.HalfLifeSecs = effHalfLife
		} else {
			fs.DecayHalfLifeSecs = effHalfLife
		}
	}
	if cf.MaxContexts != nil {
		fs.MaxContexts = modeling.IntPtr(*cf.MaxContexts)
	}
	if cf.MaxCentroids != nil {
		fs.MaxCentroids = modeling.IntPtr(*cf.MaxCentroids)
	}
	if cf.PriorAlpha > 0 {
		fs.PriorAlpha = modeling.Float64Ptr(cf.PriorAlpha)
	}
	if cf.PriorBeta > 0 {
		fs.PriorBeta = modeling.Float64Ptr(cf.PriorBeta)
	}
	if cf.DriftK > 0 {
		fs.DriftK = modeling.Float64Ptr(cf.DriftK)
	}
	if cf.ThresholdH > 0 {
		fs.ThresholdH = modeling.Float64Ptr(cf.ThresholdH)
	}
	if cf.SubkeyTTL != "" {
		ms, err := contract.ParseDurationMS(cf.SubkeyTTL)
		if err != nil {
			return fs, err
		}
		if ms > 0 {
			fs.SubkeyTTLSecs = modeling.Uint64Ptr(uint64(contract.CeilDiv(ms, 1000)))
		}
	}

	// Category entries cap.
	maxEntries := cf.MaxEntries
	if maxEntries <= 0 {
		maxEntries = cf.MaxCategories
	}
	if maxEntries > 0 {
		fs.MaxEntries = modeling.IntPtr(maxEntries)
	}

	// Window/distinct buckets & bucket_secs.
	bucketSecs := cf.BucketSecs
	numBuckets := cf.NumBuckets
	if numBuckets <= 0 {
		numBuckets = cf.Buckets
	}
	if cf.Duration != "" && cf.Resolution != "" {
		durMS, err := contract.ParseDurationMS(cf.Duration)
		if err != nil {
			return fs, err
		}
		resMS, err := contract.ParseDurationMS(cf.Resolution)
		if err != nil {
			return fs, err
		}
		if resMS > 0 && durMS > 0 {
			if bucketSecs == 0 {
				bucketSecs = uint64(contract.CeilDiv(resMS, 1000))
			}
			if numBuckets <= 0 {
				numBuckets = int(contract.CeilDiv(durMS, resMS))
			}
		}
	}
	if bucketSecs > 0 {
		fs.BucketSecs = modeling.Uint64Ptr(bucketSecs)
	}
	if numBuckets > 0 {
		fs.NumBuckets = modeling.IntPtr(numBuckets)
	}

	exact := cf.ExactThreshold
	if exact <= 0 {
		exact = cf.Exact
	}
	if exact > 0 {
		fs.ExactThreshold = modeling.IntPtr(exact)
	}
	prec := cf.Precision
	if prec == 0 {
		prec = cf.P
	}
	if prec > 0 {
		fs.Precision = modeling.Uint8Ptr(prec)
	}

	// Timezone offset resolution (DST-aware at refTimeMS).
	if cf.TzOffsetMins != nil {
		v := *cf.TzOffsetMins
		fs.TzOffsetMins = &v
	} else if cf.Timezone != "" {
		loc, err := time.LoadLocation(cf.Timezone)
		if err != nil {
			return fs, fmt.Errorf("load timezone %q: %w", cf.Timezone, err)
		}
		refTime := time.Now()
		if refTimeMS != 0 {
			refTime = time.UnixMilli(refTimeMS)
		}
		_, offsetSecs := refTime.In(loc).Zone()
		offMins := int32(offsetSecs / 60)
		fs.TzOffsetMins = &offMins
	}

	return fs, nil
}

// ConvertObservations maps a Platypus script observation map into typed modeling
// Observations and matching FeatureOps guided by the declared ModelSpec.
func ConvertObservations(spec modeling.ModelSpec, raw map[string]any) (map[string]modeling.Observation, map[string]modeling.FeatureOp, error) {
	obsMap := make(map[string]modeling.Observation, len(raw))
	opMap := make(map[string]modeling.FeatureOp, len(raw))

	for fname, val := range raw {
		if val == nil {
			continue
		}
		fspec, declared := spec.SpecFor(fname)
		pt := fspec.Type
		if !declared || pt == "" {
			if spec.StrictSchema {
				return nil, nil, fmt.Errorf("feature %q is undeclared in strict_schema model %q", fname, spec.Name)
			}
			// Infer primitive type for ad-hoc schemas when strict_schema is false.
			switch tv := val.(type) {
			case string:
				pt = modeling.PrimitiveCategoryFreq
			case map[string]any:
				if _, hasCtx := tv["context"]; hasCtx {
					pt = modeling.PrimitiveContextualNumeric
				} else {
					pt = modeling.PrimitiveRateStats
				}
			default:
				pt = modeling.PrimitiveNumericStats
			}
		}

		switch pt {
		case modeling.PrimitiveNumericStats:
			v, err := toFloat64(val)
			if err != nil {
				return nil, nil, fmt.Errorf("feature %q expects numeric value: %w", fname, err)
			}
			obsMap[fname] = modeling.NumericObs(v)
			op := modeling.ObserveNumericOp(v)
			op.ClampSigma = fspec.ClampSigma
			op.DecayHalfLifeSecs = fspec.DecayHalfLifeSecs
			opMap[fname] = op

		case modeling.PrimitiveEMA:
			v, err := toFloat64(val)
			if err != nil {
				return nil, nil, fmt.Errorf("feature %q expects numeric value: %w", fname, err)
			}
			obsMap[fname] = modeling.NumericObs(v)
			op := modeling.UpdateEMAOp(v)
			if fspec.HalfLifeSecs != nil {
				op.HalfLifeSecs = fspec.HalfLifeSecs
			} else if fspec.DecayHalfLifeSecs != nil {
				op.HalfLifeSecs = fspec.DecayHalfLifeSecs
			}
			opMap[fname] = op

		case modeling.PrimitiveHyperLogLog:
			switch tv := val.(type) {
			case string:
				obsMap[fname] = modeling.CategoryObs(tv)
				op := modeling.ObserveHLLOp(tv)
				op.Precision = fspec.Precision
				opMap[fname] = op
			case []string:
				if len(tv) > modeling.MaxBatchObservations {
					return nil, nil, fmt.Errorf("feature %q batch length (%d) exceeds maximum %d", fname, len(tv), modeling.MaxBatchObservations)
				}
				if len(tv) > 0 {
					items := append([]string(nil), tv...)
					obsMap[fname] = modeling.CategoryBatchObs(items)
					op := modeling.ObserveHLLBatchOp(items)
					op.Precision = fspec.Precision
					opMap[fname] = op
				}
			case []any:
				if len(tv) > modeling.MaxBatchObservations {
					return nil, nil, fmt.Errorf("feature %q batch length (%d) exceeds maximum %d", fname, len(tv), modeling.MaxBatchObservations)
				}
				items := make([]string, len(tv))
				for i, elem := range tv {
					s, ok := elem.(string)
					if !ok {
						return nil, nil, fmt.Errorf("feature %q list element %d expects string, got %T", fname, i, elem)
					}
					items[i] = s
				}
				if len(items) > 0 {
					obsMap[fname] = modeling.CategoryBatchObs(items)
					op := modeling.ObserveHLLBatchOp(items)
					op.Precision = fspec.Precision
					opMap[fname] = op
				}
			default:
				return nil, nil, fmt.Errorf("feature %q expects string or string list, got %T", fname, val)
			}

		case modeling.PrimitiveContextualNumeric:
			m, ok := val.(map[string]any)
			if !ok {
				return nil, nil, fmt.Errorf("feature %q expects map {context, value}, got %T", fname, val)
			}
			rawCtx, hasCtx := m["context"]
			if !hasCtx {
				return nil, nil, fmt.Errorf("feature %q missing required key \"context\"", fname)
			}
			ctxKey, ok := rawCtx.(string)
			if !ok || ctxKey == "" {
				return nil, nil, fmt.Errorf("feature %q context expects non-empty string, got %T", fname, rawCtx)
			}
			rawVal, hasVal := m["value"]
			if !hasVal {
				return nil, nil, fmt.Errorf("feature %q missing required key \"value\"", fname)
			}
			v, err := toFloat64(rawVal)
			if err != nil {
				return nil, nil, fmt.Errorf("feature %q value: %w", fname, err)
			}
			obsMap[fname] = modeling.ContextualObs(ctxKey, v)
			op := modeling.ObserveContextualNumericOp(ctxKey, v)
			op.MaxContexts = fspec.MaxContexts
			op.ClampSigma = fspec.ClampSigma
			op.DecayHalfLifeSecs = fspec.DecayHalfLifeSecs
			opMap[fname] = op

		case modeling.PrimitiveQuantile:
			switch tv := val.(type) {
			case []any:
				if len(tv) > modeling.MaxBatchObservations {
					return nil, nil, fmt.Errorf("feature %q batch length (%d) exceeds maximum %d", fname, len(tv), modeling.MaxBatchObservations)
				}
				vals := make([]float64, len(tv))
				for i, elem := range tv {
					fv, err := toFloat64(elem)
					if err != nil {
						return nil, nil, fmt.Errorf("feature %q list element %d expects number: %w", fname, i, err)
					}
					vals[i] = fv
				}
				if len(vals) > 0 {
					obsMap[fname] = modeling.NumericBatchObs(vals)
					op := modeling.ObserveQuantileBatchOp(vals)
					op.MaxCentroids = fspec.MaxCentroids
					opMap[fname] = op
				}
			case []float64:
				if len(tv) > modeling.MaxBatchObservations {
					return nil, nil, fmt.Errorf("feature %q batch length (%d) exceeds maximum %d", fname, len(tv), modeling.MaxBatchObservations)
				}
				if len(tv) > 0 {
					vals := append([]float64(nil), tv...)
					obsMap[fname] = modeling.NumericBatchObs(vals)
					op := modeling.ObserveQuantileBatchOp(vals)
					op.MaxCentroids = fspec.MaxCentroids
					opMap[fname] = op
				}
			case []int64:
				if len(tv) > modeling.MaxBatchObservations {
					return nil, nil, fmt.Errorf("feature %q batch length (%d) exceeds maximum %d", fname, len(tv), modeling.MaxBatchObservations)
				}
				if len(tv) > 0 {
					vals := make([]float64, len(tv))
					for i, iv := range tv {
						vals[i] = float64(iv)
					}
					obsMap[fname] = modeling.NumericBatchObs(vals)
					op := modeling.ObserveQuantileBatchOp(vals)
					op.MaxCentroids = fspec.MaxCentroids
					opMap[fname] = op
				}
			case []int:
				if len(tv) > modeling.MaxBatchObservations {
					return nil, nil, fmt.Errorf("feature %q batch length (%d) exceeds maximum %d", fname, len(tv), modeling.MaxBatchObservations)
				}
				if len(tv) > 0 {
					vals := make([]float64, len(tv))
					for i, iv := range tv {
						vals[i] = float64(iv)
					}
					obsMap[fname] = modeling.NumericBatchObs(vals)
					op := modeling.ObserveQuantileBatchOp(vals)
					op.MaxCentroids = fspec.MaxCentroids
					opMap[fname] = op
				}
			default:
				v, err := toFloat64(val)
				if err != nil {
					return nil, nil, fmt.Errorf("feature %q expects numeric value or number list: %w", fname, err)
				}
				obsMap[fname] = modeling.NumericObs(v)
				op := modeling.ObserveQuantileOp(v)
				op.MaxCentroids = fspec.MaxCentroids
				opMap[fname] = op
			}

		case modeling.PrimitiveChangePoint:
			v, err := toFloat64(val)
			if err != nil {
				return nil, nil, fmt.Errorf("feature %q expects numeric value: %w", fname, err)
			}
			obsMap[fname] = modeling.NumericObs(v)
			op := modeling.ObserveChangePointOp(v)
			op.DriftK = fspec.DriftK
			op.ThresholdH = fspec.ThresholdH
			op.AutoReset = fspec.AutoReset
			opMap[fname] = op

		case modeling.PrimitiveRollingWindow:
			v, err := toFloat64(val)
			if err != nil {
				return nil, nil, fmt.Errorf("feature %q expects numeric value: %w", fname, err)
			}
			obsMap[fname] = modeling.NumericObs(v)
			op := modeling.ObserveWindowOp(v)
			op.BucketSecs = fspec.BucketSecs
			op.NumBuckets = fspec.NumBuckets
			opMap[fname] = op

		case modeling.PrimitivePeriodicProfile:
			v, err := toFloat64(val)
			if err != nil {
				return nil, nil, fmt.Errorf("feature %q expects numeric value: %w", fname, err)
			}
			obsMap[fname] = modeling.NumericObs(v)
			op := modeling.ObservePeriodicOp(v)
			op.Cycle = fspec.Cycle
			op.TzOffsetMins = fspec.TzOffsetMins
			op.DecayHalfLifeSecs = fspec.DecayHalfLifeSecs
			opMap[fname] = op

		case modeling.PrimitiveCategoryFreq:
			s, ok := val.(string)
			if !ok {
				return nil, nil, fmt.Errorf("feature %q expects string category, got %T", fname, val)
			}
			obsMap[fname] = modeling.CategoryObs(s)
			op := modeling.ObserveCategoryOp(s, 1)
			op.MaxEntries = fspec.MaxEntries
			op.SubkeyTTLSecs = fspec.SubkeyTTLSecs
			op.DecayHalfLifeSecs = fspec.DecayHalfLifeSecs
			opMap[fname] = op

		case modeling.PrimitiveRollingDistinct:
			switch tv := val.(type) {
			case string:
				obsMap[fname] = modeling.CategoryObs(tv)
				op := modeling.ObserveRollingDistinctOp(tv)
				op.BucketSecs = fspec.BucketSecs
				op.NumBuckets = fspec.NumBuckets
				op.ExactThreshold = fspec.ExactThreshold
				op.Precision = fspec.Precision
				op.HistoryClampSigma = fspec.HistoryClampSigma
				opMap[fname] = op
			case []any:
				items := make([]string, len(tv))
				for i, elem := range tv {
					s, ok := elem.(string)
					if !ok {
						return nil, nil, fmt.Errorf("feature %q list element %d expects string, got %T", fname, i, elem)
					}
					items[i] = s
				}
				if len(items) > 1 {
					return nil, nil, fmt.Errorf("feature %q: multi-item rolling_distinct batch (%d items) is rejected to prevent gate bypass; submit one item per observation", fname, len(items))
				}
				if len(items) == 1 {
					obsMap[fname] = modeling.CategoryObs(items[0])
					op := modeling.ObserveRollingDistinctOp(items[0])
					op.BucketSecs = fspec.BucketSecs
					op.NumBuckets = fspec.NumBuckets
					op.ExactThreshold = fspec.ExactThreshold
					op.Precision = fspec.Precision
					op.HistoryClampSigma = fspec.HistoryClampSigma
					opMap[fname] = op
				}
			default:
				return nil, nil, fmt.Errorf("feature %q expects string or string list, got %T", fname, val)
			}

		case modeling.PrimitiveRateStats:
			m, ok := val.(map[string]any)
			if !ok {
				return nil, nil, fmt.Errorf("feature %q expects map {successes, trials}, got %T", fname, val)
			}
			succ, err := toUint64(m["successes"])
			if err != nil {
				return nil, nil, fmt.Errorf("feature %q successes: %w", fname, err)
			}
			trials, err := toUint64(m["trials"])
			if err != nil {
				return nil, nil, fmt.Errorf("feature %q trials: %w", fname, err)
			}
			obsMap[fname] = modeling.RateObs(succ, trials)
			op := modeling.ObserveRateOp(succ, trials)
			op.PriorAlpha = fspec.PriorAlpha
			op.PriorBeta = fspec.PriorBeta
			op.DecayHalfLifeSecs = fspec.DecayHalfLifeSecs
			opMap[fname] = op

		default:
			return nil, nil, fmt.Errorf("feature %q has unsupported primitive type %q", fname, pt)
		}
	}
	return obsMap, opMap, nil
}

// EvalResultToMap converts a modeling.EvalResult into a Platypus-friendly map[string]any.
func EvalResultToMap(res *modeling.EvalResult) map[string]any {
	if res == nil {
		return map[string]any{
			"status": "cold",
			"score":  0.0,
		}
	}
	reasons := make([]any, len(res.Reasons))
	for i, r := range res.Reasons {
		reasons[i] = r
	}
	features := make(map[string]any, len(res.Features))
	for k, fe := range res.Features {
		if fe == nil {
			continue
		}
		feReasons := make([]any, len(fe.Reasons))
		for i, r := range fe.Reasons {
			feReasons[i] = r
		}
		features[k] = map[string]any{
			"feature":           fe.Feature,
			"primitive_type":    string(fe.PrimitiveType),
			"status":            fe.Status,
			"maturity":          string(fe.Maturity),
			"effective_samples": int64(fe.EffectiveSamples),
			"score":             fe.Score,
			"severity":          fe.Severity,
			"reasons":           feReasons,
			"metrics":           normalizePlatypusMap(fe.Metrics),
		}
	}
	out := map[string]any{
		"entity_key":           res.EntityKey,
		"status":               res.Status,
		"score":                res.Score,
		"severity":             res.Severity,
		"maturity":             string(res.Maturity),
		"is_unknown":           res.IsUnknown,
		"gated":                res.Gated,
		"learning":             res.Learning,
		"window_only":          res.WindowOnly,
		"fallback_used":        res.FallbackUsed,
		"reasons":              reasons,
		"in_gate_scored_count": int64(res.InGateScoredCount),
		"features":             features,
		"metrics":              normalizePlatypusMap(res.Metrics),
	}
	if res.GateScore != nil {
		out["gate_score"] = *res.GateScore
	}
	return out
}

// DriftResultToMap converts a modeling.DriftResult into a Platypus-friendly map[string]any.
func DriftResultToMap(res *modeling.DriftResult) map[string]any {
	if res == nil {
		return map[string]any{
			"status": "incompatible",
			"score":  0.0,
		}
	}
	features := make(map[string]any, len(res.Features))
	for k, fd := range res.Features {
		if fd == nil {
			continue
		}
		fm := map[string]any{
			"feature_name":   fd.FeatureName,
			"primitive_type": fd.PrimitiveType,
			"drift_score":    fd.DriftScore,
			"status":         fd.Status,
			"metrics":        normalizePlatypusMap(fd.Metrics),
		}
		if fd.PSI != nil {
			fm["psi"] = *fd.PSI
		}
		if fd.JSD != nil {
			fm["jsd"] = *fd.JSD
		}
		if fd.Wasserstein1 != nil {
			fm["wasserstein_1"] = *fd.Wasserstein1
		}
		features[k] = fm
	}
	status := "ok"
	driftStatus := res.Status
	if res.Status == "incompatible" {
		status = "incompatible"
	} else if res.Status == "insufficient_samples" {
		status = "cold"
	} else if len(res.Features) > 0 {
		allInsufficient := true
		for _, fd := range res.Features {
			if fd != nil && fd.Status != "insufficient_samples" {
				allInsufficient = false
				break
			}
		}
		if allInsufficient {
			status = "cold"
			driftStatus = "insufficient_samples"
		}
	}
	return map[string]any{
		"status":       status,
		"drift_status": driftStatus,
		"score":        res.OverallDriftScore,
		"features":     features,
	}
}

func normalizePlatypusMap(in map[string]any) map[string]any {
	if in == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = normalizePlatypusValue(v)
	}
	return out
}

func normalizePlatypusValue(v any) any {
	switch tv := v.(type) {
	case json.Number:
		s := tv.String()
		if !strings.ContainsAny(s, ".eE") {
			if iv, err := strconv.ParseInt(s, 10, 64); err == nil {
				return iv
			}
		}
		if fv, err := tv.Float64(); err == nil {
			return fv
		}
		return s
	case int:
		return int64(tv)
	case int8:
		return int64(tv)
	case int16:
		return int64(tv)
	case int32:
		return int64(tv)
	case uint:
		return int64(tv)
	case uint8:
		return int64(tv)
	case uint16:
		return int64(tv)
	case uint32:
		return int64(tv)
	case uint64:
		if tv > math.MaxInt64 {
			return float64(tv)
		}
		return int64(tv)
	case float32:
		return float64(tv)
	case map[string]any:
		return normalizePlatypusMap(tv)
	case []string:
		res := make([]any, len(tv))
		for i, s := range tv {
			res[i] = s
		}
		return res
	case []any:
		res := make([]any, len(tv))
		for i, e := range tv {
			res[i] = normalizePlatypusValue(e)
		}
		return res
	default:
		return v
	}
}

func toFloat64(v any) (float64, error) {
	switch tv := v.(type) {
	case float64:
		return tv, nil
	case float32:
		return float64(tv), nil
	case json.Number:
		return tv.Float64()
	case int:
		return float64(tv), nil
	case int64:
		return float64(tv), nil
	case int32:
		return float64(tv), nil
	case uint64:
		return float64(tv), nil
	case uint:
		return float64(tv), nil
	default:
		return 0, fmt.Errorf("cannot convert %T to float64", v)
	}
}

func toUint64(v any) (uint64, error) {
	switch tv := v.(type) {
	case uint64:
		return tv, nil
	case int64:
		if tv < 0 {
			return 0, fmt.Errorf("negative integer %d", tv)
		}
		return uint64(tv), nil
	case int:
		if tv < 0 {
			return 0, fmt.Errorf("negative integer %d", tv)
		}
		return uint64(tv), nil
	case json.Number:
		u, err := strconv.ParseUint(tv.String(), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid non-negative integer %q: %w", tv.String(), err)
		}
		return u, nil
	case float64:
		if tv < 0 || math.IsNaN(tv) || math.IsInf(tv, 0) || tv != math.Trunc(tv) || tv >= 0x1p64 {
			return 0, fmt.Errorf("invalid non-negative integer %v", tv)
		}
		return uint64(tv), nil
	default:
		return 0, fmt.Errorf("cannot convert %T to uint64", v)
	}
}

func normalizePeerKey(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "peer:") {
		return raw
	}
	return "peer:" + raw
}
