package modeling

import (
	"fmt"
	"math"
	"sort"
)

// DriftStatus classifies a [0, 1] drift score identically to ModelKV's drift_status.
func DriftStatus(score float64) string {
	if score >= 0.25 {
		return "significant_drift"
	}
	if score >= 0.10 {
		return "moderate_drift"
	}
	return "stable"
}

// ComputeDrift compares two EntityStates feature-by-feature using symmetric PSI, JSD (base-2),
// 1D analytic Gaussian/Bernoulli Wasserstein-1, and scale-invariant window diffs (CE-17).
func ComputeDrift(spec ModelSpec, left, right *EntityState, features []string, minSamples uint64) (*DriftResult, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	nameSet := make(map[string]struct{})
	if len(features) > 0 {
		for _, f := range features {
			nameSet[f] = struct{}{}
		}
	} else {
		if left != nil {
			for k := range left.Features {
				nameSet[k] = struct{}{}
			}
		}
		if right != nil {
			for k := range right.Features {
				nameSet[k] = struct{}{}
			}
		}
	}
	names := make([]string, 0, len(nameSet))
	for k := range nameSet {
		names = append(names, k)
	}
	sort.Strings(names)

	res := &DriftResult{
		Status:   "stable",
		Features: make(map[string]*FeatureDrift, len(names)),
	}
	maxDrift := 0.0

	for _, fname := range names {
		var lSt, rSt FeatureState
		if left != nil && left.Features != nil {
			lSt = left.Features[fname]
		}
		if right != nil && right.Features != nil {
			rSt = right.Features[fname]
		}

		var fd *FeatureDrift
		switch {
		case lSt != nil && rSt != nil:
			if err := lSt.Validate(); err != nil {
				return nil, fmt.Errorf("drift left feature %q invalid: %w", fname, err)
			}
			if err := rSt.Validate(); err != nil {
				return nil, fmt.Errorf("drift right feature %q invalid: %w", fname, err)
			}
			// Check primitive type and config compatibility BEFORE applying minSamples threshold.
			if incompat := checkPairCompatibility(fname, lSt, rSt); incompat != nil {
				fd = incompat
			} else if minSamples > 0 && (lSt.SampleCount() < minSamples || rSt.SampleCount() < minSamples) {
				fd = &FeatureDrift{
					FeatureName:   fname,
					PrimitiveType: string(lSt.Type()),
					DriftScore:    0.0,
					Status:        "insufficient_samples",
					Metrics: map[string]any{
						"left_samples":  lSt.SampleCount(),
						"right_samples": rSt.SampleCount(),
						"min_samples":   minSamples,
					},
				}
			} else {
				fd = computePairDrift(fname, lSt, rSt)
			}
		case lSt != nil && rSt == nil:
			if err := lSt.Validate(); err != nil {
				return nil, fmt.Errorf("drift left feature %q invalid: %w", fname, err)
			}
			fd = &FeatureDrift{
				FeatureName:   fname,
				PrimitiveType: string(lSt.Type()),
				DriftScore:    1.0,
				Status:        "incompatible",
				Metrics:       map[string]any{"missing_in": "right"},
			}
		case lSt == nil && rSt != nil:
			if err := rSt.Validate(); err != nil {
				return nil, fmt.Errorf("drift right feature %q invalid: %w", fname, err)
			}
			fd = &FeatureDrift{
				FeatureName:   fname,
				PrimitiveType: string(rSt.Type()),
				DriftScore:    1.0,
				Status:        "incompatible",
				Metrics:       map[string]any{"missing_in": "left"},
			}
		default:
			continue
		}

		if fd.Status == "incompatible" {
			res.IncompatibleCount++
		}
		if fd.DriftScore > maxDrift {
			maxDrift = fd.DriftScore
		}
		res.Features[fname] = fd
	}

	res.OverallDriftScore = maxDrift
	if res.IncompatibleCount > 0 {
		res.Status = "incompatible"
	} else {
		res.Status = DriftStatus(maxDrift)
	}
	return res, nil
}

func checkPairCompatibility(fname string, left, right FeatureState) *FeatureDrift {
	if left.Type() != right.Type() {
		return &FeatureDrift{
			FeatureName:   fname,
			PrimitiveType: fmt.Sprintf("%s -> %s", left.Type(), right.Type()),
			DriftScore:    1.0,
			Status:        "incompatible",
			Metrics:       map[string]any{"type_changed": true},
		}
	}
	switch l := left.(type) {
	case *RollingDistinctState:
		r := right.(*RollingDistinctState)
		if l.BucketSecs != r.BucketSecs || l.NumBuckets != r.NumBuckets {
			return &FeatureDrift{
				FeatureName:   fname,
				PrimitiveType: string(PrimitiveRollingDistinct),
				DriftScore:    1.0,
				Status:        "incompatible",
				Metrics: map[string]any{
					"bucket_config_mismatch": true,
					"left_bucket_secs":       l.BucketSecs,
					"right_bucket_secs":      r.BucketSecs,
					"left_num_buckets":       l.NumBuckets,
					"right_num_buckets":      r.NumBuckets,
				},
			}
		}
	case *PeriodicProfileState:
		r := right.(*PeriodicProfileState)
		cycleMismatch := l.Cycle != r.Cycle || len(l.Slots) != len(r.Slots)
		tzMismatch := l.TzOffsetMins != r.TzOffsetMins
		if cycleMismatch || tzMismatch {
			return &FeatureDrift{
				FeatureName:   fname,
				PrimitiveType: string(PrimitivePeriodicProfile),
				DriftScore:    1.0,
				Status:        "incompatible",
				Metrics: map[string]any{
					"cycle_mismatch":    cycleMismatch,
					"timezone_mismatch": tzMismatch,
				},
			}
		}
	case *RollingWindowState:
		r := right.(*RollingWindowState)
		if l.BucketSecs != r.BucketSecs || l.NumBuckets != r.NumBuckets {
			return &FeatureDrift{
				FeatureName:   fname,
				PrimitiveType: string(PrimitiveRollingWindow),
				DriftScore:    1.0,
				Status:        "incompatible",
				Metrics: map[string]any{
					"bucket_config_mismatch": true,
					"left_bucket_secs":       l.BucketSecs,
					"right_bucket_secs":      r.BucketSecs,
					"left_num_buckets":       l.NumBuckets,
					"right_num_buckets":      r.NumBuckets,
				},
			}
		}
	}
	return nil
}

func computePairDrift(fname string, left, right FeatureState) *FeatureDrift {
	if incompat := checkPairCompatibility(fname, left, right); incompat != nil {
		return incompat
	}

	switch l := left.(type) {
	case *NumericStatsState:
		r := right.(*NumericStatsState)
		s1 := l.ScoringStdDev()
		s2 := r.ScoringStdDev()
		dm := math.Abs((r.Mean - l.Mean) + (r.MeanResidual - l.MeanResidual))
		meanShiftSigma := normalizedShift(dm, pooledStdDev(s1, s2))
		w1 := gaussianWasserstein(dm, math.Abs(s2-s1))
		psi := symmetricGaussianPSI(dm, s1, s2)
		score := ClampF64(1.0-math.Exp(-psi*0.8), 0.0, 1.0)
		return &FeatureDrift{
			FeatureName:   fname,
			PrimitiveType: string(PrimitiveNumericStats),
			DriftScore:    score,
			Status:        DriftStatus(score),
			PSI:           Float64Ptr(psi),
			Wasserstein1:  Float64Ptr(w1),
			Metrics: map[string]any{
				"psi":              psi,
				"wasserstein_1":    w1,
				"mean_shift_sigma": meanShiftSigma,
				"left_mean":        l.Mean,
				"right_mean":       r.Mean,
				"left_std_dev":     s1,
				"right_std_dev":    s2,
			},
		}

	case *ChangePointState:
		r := right.(*ChangePointState)
		s1 := l.ScoringStdDev()
		s2 := r.ScoringStdDev()
		dm := math.Abs((r.Mean - l.Mean) + (r.MeanResidual - l.MeanResidual))
		meanShiftSigma := normalizedShift(dm, pooledStdDev(s1, s2))
		w1 := gaussianWasserstein(dm, math.Abs(s2-s1))
		psi := symmetricGaussianPSI(dm, s1, s2)
		distScore := ClampF64(1.0-math.Exp(-psi*0.8), 0.0, 1.0)
		lCusum := math.Max(l.CusumPos, l.CusumNeg)
		rCusum := math.Max(r.CusumPos, r.CusumNeg)
		cusumGap := math.Abs(rCusum-lCusum) / math.Max(math.Max(l.ThresholdH, r.ThresholdH), 1.0)
		score := math.Max(distScore, ClampF64(cusumGap*0.5, 0.0, 1.0))
		return &FeatureDrift{
			FeatureName:   fname,
			PrimitiveType: string(PrimitiveChangePoint),
			DriftScore:    score,
			Status:        DriftStatus(score),
			PSI:           Float64Ptr(psi),
			Wasserstein1:  Float64Ptr(w1),
			Metrics: map[string]any{
				"psi":                 psi,
				"wasserstein_1":       w1,
				"mean_shift_sigma":    meanShiftSigma,
				"left_mean":           l.Mean,
				"right_mean":          r.Mean,
				"left_std_dev":        s1,
				"right_std_dev":       s2,
				"left_max_cusum":      lCusum,
				"right_max_cusum":     rCusum,
				"left_change_points":  l.ChangePointsDetected,
				"right_change_points": r.ChangePointsDetected,
			},
		}

	case *RollingDistinctState:
		r := right.(*RollingDistinctState)
		if l.BucketSecs != r.BucketSecs || l.NumBuckets != r.NumBuckets {
			return &FeatureDrift{
				FeatureName:   fname,
				PrimitiveType: string(PrimitiveRollingDistinct),
				DriftScore:    1.0,
				Status:        "incompatible",
				Metrics: map[string]any{
					"bucket_config_mismatch": true,
					"left_bucket_secs":       l.BucketSecs,
					"right_bucket_secs":      r.BucketSecs,
					"left_num_buckets":       l.NumBuckets,
					"right_num_buckets":      r.NumBuckets,
				},
			}
		}
		ld := l.BaselineDistribution(nil)
		rd := r.BaselineDistribution(nil)
		s1 := ld.StdDev()
		s2 := rd.StdDev()
		dm := math.Abs((rd.Mean - ld.Mean) + (rd.MeanResidual - ld.MeanResidual))
		meanShiftSigma := normalizedShift(dm, pooledStdDev(s1, s2))
		w1 := gaussianWasserstein(dm, math.Abs(s2-s1))
		psi := symmetricGaussianPSI(dm, s1, s2)
		distScore := ClampF64(1.0-math.Exp(-psi*0.8), 0.0, 1.0)

		maxWin := l.WindowDistinct
		if r.WindowDistinct > maxWin {
			maxWin = r.WindowDistinct
		}
		if maxWin < 1 {
			maxWin = 1
		}
		var winDiff uint64
		if l.WindowDistinct >= r.WindowDistinct {
			winDiff = l.WindowDistinct - r.WindowDistinct
		} else {
			winDiff = r.WindowDistinct - l.WindowDistinct
		}
		winRel := float64(winDiff) / float64(maxWin)
		var score float64
		if ld.ClosedBuckets >= 2 && rd.ClosedBuckets >= 2 {
			score = distScore
		} else if l.WindowDistinct == 0 && r.WindowDistinct == 0 && (ld.ClosedBuckets > 0 || rd.ClosedBuckets > 0) {
			score = ClampF64(math.Abs(ld.Mean-rd.Mean)/math.Max(math.Max(ld.Mean, rd.Mean), 1.0), 0.0, 1.0)
		} else {
			score = ClampF64(winRel, 0.0, 1.0)
		}
		return &FeatureDrift{
			FeatureName:   fname,
			PrimitiveType: string(PrimitiveRollingDistinct),
			DriftScore:    score,
			Status:        DriftStatus(score),
			PSI:           Float64Ptr(psi),
			Wasserstein1:  Float64Ptr(w1),
			Metrics: map[string]any{
				"psi":                   psi,
				"wasserstein_1":         w1,
				"mean_shift_sigma":      meanShiftSigma,
				"left_bucket_mean":      ld.Mean,
				"right_bucket_mean":     rd.Mean,
				"left_bucket_std_dev":   s1,
				"right_bucket_std_dev":  s2,
				"left_window_distinct":  l.WindowDistinct,
				"right_window_distinct": r.WindowDistinct,
				"window_relative_diff":  winRel,
			},
		}

	case *RateStatsState:
		r := right.(*RateStatsState)
		// CE-17: rare-side cancellation-free Bernoulli PSI & W1.
		a1, b1 := l.PosteriorParams()
		a2, b2 := r.PosteriorParams()
		p1, q1 := a1/(a1+b1), b1/(a1+b1)
		p2, q2 := a2/(a2+b2), b2/(a2+b2)
		var delta float64
		if p1+p2 <= 1.0 {
			delta = p2 - p1
		} else {
			delta = q1 - q2
		}
		w1 := math.Abs(delta)
		psi := ClampF64(delta*(math.Log(p2/p1)-math.Log(q2/q1)), 0.0, 10.0)
		pooled := pooledStdDev(l.PosteriorStd, r.PosteriorStd)
		meanShiftSigma := normalizedShift(w1, pooled)
		score := ClampF64(-math.Expm1(-psi*1.2), 0.0, 1.0)
		return &FeatureDrift{
			FeatureName:   fname,
			PrimitiveType: string(PrimitiveRateStats),
			DriftScore:    score,
			Status:        DriftStatus(score),
			PSI:           Float64Ptr(psi),
			Wasserstein1:  Float64Ptr(w1),
			Metrics: map[string]any{
				"psi":                  psi,
				"wasserstein_1":        w1,
				"mean_shift_sigma":     meanShiftSigma,
				"left_posterior_mean":  p1,
				"right_posterior_mean": p2,
				"left_trials":          l.Trials,
				"right_trials":         r.Trials,
			},
		}

	case *CategoryFreqState:
		r := right.(*CategoryFreqState)
		lp := l.Probabilities()
		rp := r.Probabilities()
		jsd := jsdMaps(lp, rp)
		psi := psiMaps(lp, rp)
		score := ClampF64(math.Max(jsd, psi), 0.0, 1.0)
		return &FeatureDrift{
			FeatureName:   fname,
			PrimitiveType: string(PrimitiveCategoryFreq),
			DriftScore:    score,
			Status:        DriftStatus(score),
			PSI:           Float64Ptr(psi),
			JSD:           Float64Ptr(jsd),
			Metrics: map[string]any{
				"jsd":            jsd,
				"psi":            psi,
				"left_distinct":  len(lp),
				"right_distinct": len(rp),
			},
		}

	case *PeriodicProfileState:
		r := right.(*PeriodicProfileState)
		cycleMismatch := l.Cycle != r.Cycle || len(l.Slots) != len(r.Slots)
		tzMismatch := l.TzOffsetMins != r.TzOffsetMins
		if cycleMismatch || tzMismatch {
			return &FeatureDrift{
				FeatureName:   fname,
				PrimitiveType: string(PrimitivePeriodicProfile),
				DriftScore:    1.0,
				Status:        "incompatible",
				Metrics: map[string]any{
					"cycle_mismatch":    cycleMismatch,
					"timezone_mismatch": tzMismatch,
				},
			}
		}
		lp := l.SlotProbabilities()
		rp := r.SlotProbabilities()
		jsd := jsdVecs(lp, rp)
		psi := psiVecs(lp, rp)
		score := ClampF64(math.Max(jsd, psi), 0.0, 1.0)
		return &FeatureDrift{
			FeatureName:   fname,
			PrimitiveType: string(PrimitivePeriodicProfile),
			DriftScore:    score,
			Status:        DriftStatus(score),
			PSI:           Float64Ptr(psi),
			JSD:           Float64Ptr(jsd),
			Metrics: map[string]any{
				"jsd":   jsd,
				"psi":   psi,
				"slots": len(lp),
			},
		}

	case *RollingWindowState:
		r := right.(*RollingWindowState)
		if l.BucketSecs != r.BucketSecs || l.NumBuckets != r.NumBuckets {
			return &FeatureDrift{
				FeatureName:   fname,
				PrimitiveType: string(PrimitiveRollingWindow),
				DriftScore:    1.0,
				Status:        "incompatible",
				Metrics: map[string]any{
					"bucket_config_mismatch": true,
					"left_bucket_secs":       l.BucketSecs,
					"right_bucket_secs":      r.BucketSecs,
					"left_num_buckets":       l.NumBuckets,
					"right_num_buckets":      r.NumBuckets,
				},
			}
		}
		// CE-17: scale-invariant relative diff with no 1e-9 floor.
		lc, ls, lb := l.ActiveTotals(l.LastTSMS)
		rc, rs, rb := r.ActiveTotals(r.LastTSMS)
		lAvg := 0.0
		if lb > 0 {
			lAvg = ls / float64(lb)
		}
		rAvg := 0.0
		if rb > 0 {
			rAvg = rs / float64(rb)
		}
		sumScale := math.Max(math.Abs(ls), math.Abs(rs))
		avgScale := math.Max(math.Abs(lAvg), math.Abs(rAvg))
		sumRel := 0.0
		if ls != rs && sumScale != 0.0 {
			sumRel = math.Min(math.Abs(rs-ls)/sumScale, 1.0)
		}
		avgRel := 0.0
		if lAvg != rAvg && avgScale != 0.0 {
			avgRel = math.Min(math.Abs(rAvg-lAvg)/avgScale, 1.0)
		}
		maxCnt := lc
		if rc > maxCnt {
			maxCnt = rc
		}
		if maxCnt < 1 {
			maxCnt = 1
		}
		var cntDiff uint64
		if lc >= rc {
			cntDiff = lc - rc
		} else {
			cntDiff = rc - lc
		}
		cntRel := float64(cntDiff) / float64(maxCnt)
		score := ClampF64(math.Max(avgRel, math.Max(sumRel*0.8, cntRel*0.5)), 0.0, 1.0)
		return &FeatureDrift{
			FeatureName:   fname,
			PrimitiveType: string(PrimitiveRollingWindow),
			DriftScore:    score,
			Status:        DriftStatus(score),
			Metrics: map[string]any{
				"left_window_sum":    ls,
				"right_window_sum":   rs,
				"left_bucket_avg":    lAvg,
				"right_bucket_avg":   rAvg,
				"left_window_count":  lc,
				"right_window_count": rc,
				"avg_relative_diff":  avgRel,
			},
		}

	default:
		return &FeatureDrift{
			FeatureName:   fname,
			PrimitiveType: string(left.Type()),
			DriftScore:    1.0,
			Status:        "incompatible",
		}
	}
}

func symmetricGaussianPSI(dm, s1, s2 float64) float64 {
	if s1 > 0.0 && s2 > 0.0 {
		spreadGap := s1/s2 - s2/s1
		return math.Min(0.5*(spreadGap*spreadGap+(dm/s1)*(dm/s1)+(dm/s2)*(dm/s2)), 10.0)
	}
	if s1 == s2 && dm == 0.0 {
		return 0.0
	}
	return 10.0
}

func pooledStdDev(left, right float64) float64 {
	return math.Hypot(left, right) * (1.0 / math.Sqrt2)
}

func normalizedShift(gap, scale float64) float64 {
	if gap == 0.0 {
		return 0.0
	}
	if scale == 0.0 {
		return 1e6
	}
	return math.Min(gap/scale, 1e6)
}

// gaussianWasserstein computes the exact 1D Gaussian Wasserstein-1 distance E|meanGap + stdGap * Z|.
func gaussianWasserstein(meanGap, stdGap float64) float64 {
	if stdGap == 0.0 {
		return meanGap
	}
	x := (1.0 / math.Sqrt2) * (meanGap / stdGap)
	density := math.Exp(-x * x)
	erfc := ErfcAS(x)
	return meanGap*(1.0-erfc) + stdGap*math.Sqrt(2.0/math.Pi)*density
}

func psiVecs(p, q []float64) float64 {
	const eps = 1e-4
	psi := 0.0
	n := len(p)
	if len(q) < n {
		n = len(q)
	}
	for i := 0; i < n; i++ {
		a := math.Max(p[i], eps)
		b := math.Max(q[i], eps)
		psi += (b - a) * math.Log(b/a)
	}
	return math.Max(psi, 0.0)
}

func jsdVecs(p, q []float64) float64 {
	sum := 0.0
	n := len(p)
	if len(q) < n {
		n = len(q)
	}
	for i := 0; i < n; i++ {
		pi := p[i]
		qi := q[i]
		m := 0.5 * (pi + qi)
		if pi > 1e-12 && m > 1e-12 {
			sum += 0.5 * pi * math.Log2(pi/m)
		}
		if qi > 1e-12 && m > 1e-12 {
			sum += 0.5 * qi * math.Log2(qi/m)
		}
	}
	return ClampF64(sum, 0.0, 1.0)
}

func psiMaps(p, q map[string]float64) float64 {
	keys := unionMapKeys(p, q)
	const eps = 1e-4
	psi := 0.0
	for _, k := range keys {
		a := math.Max(p[k], eps)
		b := math.Max(q[k], eps)
		psi += (b - a) * math.Log(b/a)
	}
	return math.Max(psi, 0.0)
}

func jsdMaps(p, q map[string]float64) float64 {
	keys := unionMapKeys(p, q)
	sum := 0.0
	for _, k := range keys {
		pi := p[k]
		qi := q[k]
		m := 0.5 * (pi + qi)
		if pi > 1e-12 && m > 1e-12 {
			sum += 0.5 * pi * math.Log2(pi/m)
		}
		if qi > 1e-12 && m > 1e-12 {
			sum += 0.5 * qi * math.Log2(qi/m)
		}
	}
	return ClampF64(sum, 0.0, 1.0)
}

func unionMapKeys(p, q map[string]float64) []string {
	seen := make(map[string]struct{}, len(p)+len(q))
	for k := range p {
		seen[k] = struct{}{}
	}
	for k := range q {
		seen[k] = struct{}{}
	}
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
