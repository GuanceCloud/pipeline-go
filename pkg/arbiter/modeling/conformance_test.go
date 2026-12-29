package modeling

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ============================================================================
// Wave-1 ModelKV v0.8.0 Formal Invariants & Counterexample Conformance Suite
// ============================================================================

// TestCE01_UpdateGateEntityAnyNonColdAndUnobservedBypass verifies CE-1:
// On a mature entity under cold_bypass=true, UpdateGate MUST block BOTH:
//
//	(A) unobserved brand-new feature injection alongside benign observations on a mature feature, AND
//	(B) anomalous observations targeting only a cold feature (entityAnyNonCold prevents cold_bypass!).
func TestCE01_UpdateGateEntityAnyNonColdAndUnobservedBypass(t *testing.T) {
	spec := ModelSpec{
		Name: "m_ce01",
		Features: map[string]FeatureSpec{
			"f_mature": {Type: PrimitiveNumericStats, MinSamples: Uint64Ptr(3)},
			"f_cold":   {Type: PrimitiveNumericStats, MinSamples: Uint64Ptr(10)},
		},
		UpdateGate: &UpdateGateSpec{
			MaxAnomalyScore: 0.2,
			ColdBypass:      true,
		},
	}
	eng := NewEngine()
	ent := NewEntityState("u1")
	t0 := int64(1_700_000_000_000)

	// Train f_mature to Mature (20 samples) and f_cold to Cold (2 samples)
	for i := int64(0); i < 20; i++ {
		ops := map[string]FeatureOp{
			"f_mature": ObserveNumericOp(10.0 + float64(i%2)),
		}
		if i < 2 {
			ops["f_cold"] = ObserveNumericOp(5.0)
		}
		require.NoError(t, ApplyFeatureOps(ent, ops, t0+i*1000, spec))
	}
	assert.Equal(t, 1, ent.Meta.NonColdFeatureCount)
	assert.True(t, ent.AnyNonCold(spec))

	// Trace A: Benign observation on f_mature while injecting unobserved brand-new feature f_new
	nextA, resA, err := eng.EvalAndUpdate(spec, ent, EvalUpdateRequest{
		EntityKey:    "u1",
		EventTSMS:    t0 + 30000,
		Observations: map[string]Observation{"f_mature": NumericObs(10.5)},
		Ops:          map[string]FeatureOp{"f_new": ObserveNumericOp(99999.0)},
	}, nil)
	require.NoError(t, err)
	assert.True(t, resA.Gated, "CE-1A: unobserved new feature bypassed UpdateGate on mature entity")
	assert.Equal(t, "blocked", resA.Learning)
	assert.Nil(t, nextA.Features["f_new"])

	// Trace B: Anomalous observation ONLY on f_cold (count=2, exceeds_max -> score=0.25 > 0.2)
	// MUST NOT receive cold_bypass because u1 already has non-cold feature f_mature!
	nextB, resB, err := eng.EvalAndUpdate(spec, ent, EvalUpdateRequest{
		EntityKey:    "u1",
		EventTSMS:    t0 + 31000,
		Observations: map[string]Observation{"f_cold": NumericObs(999999.0)},
		Ops:          map[string]FeatureOp{"f_cold": ObserveNumericOp(999999.0)},
	}, nil)
	require.NoError(t, err)
	assert.True(t, resB.Gated, "CE-1B: cold_bypass escaped gate on mature entity with cold feature spike")
	assert.Equal(t, "blocked", resB.Learning)
	assert.Equal(t, uint64(2), nextB.Features["f_cold"].SampleCount())

	// Trace C: Even if observations include brand-new f_new (missing), UnknownEntityScore floor (0.65 > 0.2) gates it!
	nextC, resC, err := eng.EvalAndUpdate(spec, ent, EvalUpdateRequest{
		EntityKey:    "u1",
		EventTSMS:    t0 + 32000,
		Observations: map[string]Observation{"f_mature": NumericObs(10.5), "f_new": NumericObs(99999.0)},
		Ops:          map[string]FeatureOp{"f_new": ObserveNumericOp(99999.0)},
	}, nil)
	require.NoError(t, err)
	assert.True(t, resC.Gated, "CE-1C: observed missing feature injection must trigger G7 UnknownEntityScore floor")
	assert.Nil(t, nextC.Features["f_new"])
}

// TestCE09_PeriodicDecayUnderflowNoBrick verifies CE-9:
// PeriodicProfileState::merge after extreme decay underflow MUST set Weight=MinPositiveF64,
// WeightSq=0, WeightCorrection=0 so weight_sq <= weight^2 holds and state never bricks.
func TestCE09_PeriodicDecayUnderflowNoBrick(t *testing.T) {
	a, err := NewPeriodicProfileState(CycleHourly24, 0)
	require.NoError(t, err)
	require.NoError(t, a.ObserveWithDecay(1.0, 0, Float64Ptr(1.0)))
	require.NoError(t, a.ObserveWithDecay(1.0, 3_600_000, nil))
	require.NoError(t, a.ObserveWithDecay(1.0, 7_200_000, nil))
	require.NoError(t, a.Validate())

	b, err := NewPeriodicProfileState(CycleHourly24, 0)
	require.NoError(t, err)
	require.NoError(t, b.ObserveWithDecay(1.0, 10_800_000, Float64Ptr(1.0)))
	require.NoError(t, b.Validate())

	require.NoError(t, a.MergePeriodic(b))
	require.NoError(t, a.Validate(), "CE-9: PeriodicProfileState::merge bricked state with weight_sq > weight^2")
	for _, slot := range a.Slots {
		if slot.Count > 0 && slot.Weight == MinPositiveF64 {
			assert.Equal(t, 0.0, slot.WeightSq)
			assert.Equal(t, 0.0, slot.WeightCorrection)
		}
	}
	require.NoError(t, a.ObserveWithDecay(2.0, 14_400_000, nil), "CE-9: post-merge observe must succeed")
	require.NoError(t, a.Validate())
}

// TestCE10_CE26_RollingWindowNegativeAndSubnormalCleanSum verifies CE-10 & CE-26:
//   - CE-10: subnormal negative clean_sum (-5e-324) + 0.0 never divides by avg_per_bucket=-0.0 -> never NaN!
//   - CE-26: subnormal positive clean_sum scales directly without dividing first -> non-zero spike score!
func TestCE10_CE26_RollingWindowNegativeAndSubnormalCleanSum(t *testing.T) {
	// CE-10: (-f64::from_bits(1), 0.0) across 2 buckets
	wNeg, err := NewRollingWindowState(60, 12)
	require.NoError(t, err)
	require.NoError(t, wNeg.Observe(-math.Float64frombits(1), 0))
	require.NoError(t, wNeg.Observe(0.0, 60000))
	evNeg, err := wNeg.EvaluateValue("x", 0.0, 120000, nil, DirectionBoth)
	require.NoError(t, err)
	assert.True(t, IsFinite(evNeg.Score), "CE-10: score must be finite")
	ratio, ok := evNeg.Metrics["ratio_to_bucket_avg"].(float64)
	require.True(t, ok)
	assert.True(t, IsFinite(ratio), "CE-10: ratio_to_bucket_avg must never be NaN/Inf, got %v", ratio)

	// CE-26: subnormal positive clean_sum across 10 buckets with 50x spike
	wSub, err := NewRollingWindowState(60, 100)
	require.NoError(t, err)
	baseTS := int64(1_700_000_000_000)
	val := 1e-316 // subnormal!
	for b := int64(0); b < 10; b++ {
		require.NoError(t, wSub.Observe(val, baseTS+b*60000))
	}
	spike := val * 50.0
	evSub, err := wSub.EvaluateValue("w", spike, baseTS+11*60000, nil, DirectionUpper)
	require.NoError(t, err)
	assert.True(t, IsFinite(evSub.Score))
	assert.GreaterOrEqual(t, evSub.Score, 0.88, "CE-26: subnormal baseline must detect 50x spike without collapsing to 0")
}

// TestCE14_RateStatsBroadTailLargeN verifies CE-14:
// Exact empty-accumulator merge identity + closed-form Beta(1,b) + sparse + nested + grouped quadrature
// across large N (1e6 .. 1e8) and extreme fractional/integer shapes matching ModelKV's 54-digit references.
func TestCE14_RateStatsBroadTailLargeN(t *testing.T) {
	// 1. Empty default accumulator preserves source prior; explicit destination prior overrides
	src, err := NewRateStatsState(Float64Ptr(0.25), Float64Ptr(12.0), Float64Ptr(60.0))
	require.NoError(t, err)
	require.NoError(t, src.Observe(3, 8, -500, nil, nil, nil))
	merged := DefaultRateStatsState()
	require.NoError(t, merged.MergeRate(src))
	a1, b1 := merged.PosteriorParams()
	a2, b2 := src.PosteriorParams()
	assert.Equal(t, a2, a1)
	assert.Equal(t, b2, b1)

	configured, err := NewRateStatsState(Float64Ptr(3.0), Float64Ptr(4.0), nil)
	require.NoError(t, err)
	require.NoError(t, configured.MergeRate(src))
	ca, cb := configured.PosteriorParams()
	assert.Equal(t, 6.0, ca)
	assert.Equal(t, 9.0, cb)

	// 2. Beta(2, b) broad prediction tails at n = 1e6 and n = 1e8
	for _, tc := range []struct {
		b, n, k uint64
	}{
		{3, 1_000_000, 991_807},
		{3, 1_000_000, 995_903},
		{3, 1_000_000, 995_904},
		{100_000, 100_000_000, 19_250},
	} {
		base := DefaultRateStatsState()
		require.NoError(t, base.Observe(1, tc.b, 0, nil, nil, nil))
		minBK := tc.b
		maxBK := tc.k
		if tc.k < minBK {
			minBK = tc.k
			maxBK = tc.b
		}
		logProd := 0.0
		for i := uint64(1); i <= minBK; i++ {
			logProd += -math.Log1p(float64(maxBK) / float64(tc.n-tc.k+i))
		}
		expected := math.Exp(logProd) * (1.0 + float64(tc.b*tc.k)/float64(tc.n+tc.b+1))
		res, err := base.EvaluateCounts("r", tc.k, tc.n, nil, DirectionUpper)
		require.NoError(t, err)
		tail := res.Metrics["tail_p_value"].(float64)
		assert.InDelta(t, 1.0, tail/expected, 1e-8, "b=%d n=%d k=%d got=%e want=%e", tc.b, tc.n, tc.k, tail, expected)
	}

	// 3. 54-digit reference masses for large shape & fractional prior (grouped upper tail quadrature)
	for _, tc := range []struct {
		prior    float64
		expected [2]float64
	}{
		{1.0, [2]float64{5.592737024683389e-20, 3.102715396246273e-20}},
		{1.25, [2]float64{5.681953371132197e-20, 3.152550175141218e-20}},
	} {
		base, err := NewRateStatsState(Float64Ptr(tc.prior), nil, nil)
		require.NoError(t, err)
		require.NoError(t, base.Observe(19_999, 2_019_998, 0, nil, nil, nil))
		for idx, k := range []uint64{1_055_302, 1_055_771} {
			res, err := base.EvaluateCounts("r", k, 100_000_000, nil, DirectionUpper)
			require.NoError(t, err)
			tail := res.Metrics["tail_p_value"].(float64)
			assert.InDelta(t, 1.0, tail/tc.expected[idx], 1e-8, "prior=%v k=%d got=%e want=%e", tc.prior, k, tail, tc.expected[idx])
		}
	}

	// 4. Sub-unit shapes (a < 1.0) across large N = 1e8 and 1e6
	for _, tc := range []struct {
		a        float64
		b, n, k  uint64
		expected float64
	}{
		{0.5, 20_501, 100_000_000, 128_717, 3.6847918203400303e-13},
		{0.01, 20_000, 1_000_000, 10_000, 1.9978723969255974e-91},
	} {
		base, err := NewRateStatsState(Float64Ptr(tc.a), nil, nil)
		require.NoError(t, err)
		require.NoError(t, base.Observe(0, tc.b-1, 0, nil, nil, nil))
		res, err := base.EvaluateCounts("r", tc.k, tc.n, nil, DirectionUpper)
		require.NoError(t, err)
		tail := res.Metrics["tail_p_value"].(float64)
		assert.InDelta(t, 1.0, tail/tc.expected, 1e-8, "a=%v k=%d got=%e want=%e", tc.a, tc.k, tail, tc.expected)
	}

	// 5. Enormous baseline (5e17 / 1e18) small-window binomial limit match
	huge := DefaultRateStatsState()
	require.NoError(t, huge.Observe(500_000_000_000_000_000, 1_000_000_000_000_000_000, 0, nil, nil, nil))
	hugeEv, err := huge.EvaluateCounts("rate", 90, 100, nil, DirectionBoth)
	require.NoError(t, err)
	assert.InDelta(t, 0.999_925_604_437, hugeEv.Score, 1e-10)
}

// TestCE15a_CategoryFreqEvictionTiebreakDecayedVsUndecayed verifies CE-15a:
//   - Decayed entries tied at MinPositiveF64 evict the OLDER last_seen_ms BEFORE lower raw count.
//   - Undecayed entries evict lower raw count BEFORE older last_seen_ms.
func TestCE15a_CategoryFreqEvictionTiebreakDecayedVsUndecayed(t *testing.T) {
	// Decayed: "old" (count=2, ts=0) vs "mid" (count=1, ts=2_000_000) both underflow to MinPositiveF64 at ts=4_000_000
	decayed, err := NewCategoryFreqState(2, nil, Float64Ptr(1.0))
	require.NoError(t, err)
	require.NoError(t, decayed.Observe("old", 2, nil, nil, nil, 0))
	require.NoError(t, decayed.Observe("mid", 1, nil, nil, nil, 2_000_000))
	require.NoError(t, decayed.Observe("new", 1, nil, nil, nil, 4_000_000))
	_, hasMid := decayed.Entries["mid"]
	_, hasOld := decayed.Entries["old"]
	assert.True(t, hasMid && !hasOld, "CE-15a decayed: ancient 'old' must be evicted before newer 'mid'")

	// Undecayed: "old" (count=2, ts=0) vs "mid" (count=1, ts=2_000_000) -> lower count ("mid") is evicted!
	undecayed, err := NewCategoryFreqState(2, nil, nil)
	require.NoError(t, err)
	require.NoError(t, undecayed.Observe("old", 2, nil, nil, nil, 0))
	require.NoError(t, undecayed.Observe("mid", 1, nil, nil, nil, 2_000_000))
	require.NoError(t, undecayed.Observe("new", 3, nil, nil, nil, 4_000_000))
	_, uHasMid := undecayed.Entries["mid"]
	_, uHasOld := undecayed.Entries["old"]
	assert.True(t, uHasOld && !uHasMid, "CE-15a undecayed: lower-count 'mid' must be evicted before higher-count 'old'")
}

// TestCE16_Murmur3AndErtlHLLMonotonicityAndFold verifies CE-16 & PRIM-10:
//   - Murmur3X64_128 deterministic across all tail lengths 0..33
//   - Raising any HLL register (including filling the last zero register at p=8) NEVER lowers Ertl estimate
//   - FoldHLLRegisters from p_hi -> p_lo bijectively matches direct insertion at p_lo!
func TestCE16_Murmur3AndErtlHLLMonotonicityAndFold(t *testing.T) {
	// Empty input seed=0 -> (0, 0)
	h1, h2 := Murmur3X64_128(nil, 0)
	assert.Equal(t, uint64(0), h1)
	assert.Equal(t, uint64(0), h2)

	// Determinism & full avalanche across all tail lengths 0..33
	prev := uint64(0)
	for length := 1; length <= 33; length++ {
		buf := make([]byte, length)
		for i := range buf {
			buf[i] = byte('a' + (i % 26))
		}
		a1, a2 := Murmur3X64_128(buf, HLLHashSeed)
		b1, b2 := Murmur3X64_128(buf, HLLHashSeed)
		assert.Equal(t, a1, b1)
		assert.Equal(t, a2, b2)
		assert.NotEqual(t, prev, a1)
		prev = a1
	}

	// Bit-for-bit cross-verification against ModelKV Rust reference (partial_baselines.rs):
	// Inserting "0".."499" and "0".."599" at p=8 with HLLHashSeed must yield exact legacy counts 549 and 656.
	legacyEstimate := func(regs []byte, p uint8) uint64 {
		hist := BuildRhoHist(regs)
		m := float64(int(1) << p)
		zeros := float64(hist[0])
		sum := 0.0
		for r, c := range hist {
			sum += float64(c) * pow2Neg[r]
		}
		raw := (0.7213 / (1.0 + 1.079/m)) * m * m / sum
		if zeros > 0.0 && raw <= 2.5*m {
			return uint64(math.Round(m * math.Log(m/zeros)))
		}
		return uint64(math.Round(raw))
	}
	for _, ref := range []struct {
		count  int
		legacy uint64
	}{{500, 549}, {600, 656}} {
		r := make([]byte, 256)
		for i := 0; i < ref.count; i++ {
			idx, rho := HLLHash64ToRegister(HLLHash64(itoa(i)), 8)
			if rho > r[idx] {
				r[idx] = rho
			}
		}
		assert.Equal(t, ref.legacy, legacyEstimate(r, 8), "Murmur3X64_128 + HLL register mapping must match ModelKV Rust bit-for-bit for n=%d", ref.count)
	}

	// CE-16 last-zero transition monotonicity at p=8
	regs := make([]byte, 256)
	for i := range regs {
		regs[i] = 1
	}
	regs[0] = 0
	before := EstimateHLLCardinality(regs)
	regs[0] = 1
	after := EstimateHLLCardinality(regs)
	assert.GreaterOrEqual(t, after, before, "CE-16: filling last zero register dropped estimate from %d to %d", before, after)

	// Monotonicity across sequential insertions for p=6..10
	for p := uint8(6); p <= 10; p++ {
		r := make([]byte, 1<<p)
		prevCard := uint64(0)
		for i := 0; i < (4 << p); i++ {
			idx, rho := HLLHash64ToRegister(HLLHash64("item:"+itoa(i)), p)
			if rho > r[idx] {
				r[idx] = rho
				card := EstimateHLLCardinality(r)
				assert.GreaterOrEqual(t, card, prevCard, "CE-16: p=%d i=%d reg advance lowered card", p, i)
				prevCard = card
			}
		}
	}

	// PRIM-10: Folding bijection p_hi -> p_lo matches direct insertion bit-for-bit!
	items := make([]string, 2400)
	for i := range items {
		items[i] = "union:" + itoa(i)
	}
	for lowP := uint8(6); lowP <= 10; lowP++ {
		direct := make([]byte, 1<<lowP)
		for _, it := range items {
			idx, rho := HLLHash64ToRegister(HLLHash64(it), lowP)
			if rho > direct[idx] {
				direct[idx] = rho
			}
		}
		for highP := lowP + 1; highP <= 12; highP++ {
			high := make([]byte, 1<<highP)
			for _, it := range items {
				idx, rho := HLLHash64ToRegister(HLLHash64(it), highP)
				if rho > high[idx] {
					high[idx] = rho
				}
			}
			folded, err := FoldHLLRegisters(high, lowP)
			require.NoError(t, err)
			assert.Equal(t, direct, folded, "PRIM-10: fold p=%d->%d must bijectively match direct insertion", highP, lowP)
			assert.Equal(t, EstimateHLLCardinality(direct), EstimateHLLCardinality(folded))
		}
	}
}

// TestCE17_RateStatsAndDriftScaleInvariance verifies CE-17:
//   - RateStats preserves rare outcomes symmetrically at both ends of [0, 1] (trials = 1e18)
//   - RateStats drift preserves rare successes & failures identically (p ≈ 0 vs p ≈ 1)
//   - RollingWindow drift & NumericStats drift are strictly unit-scale invariant (1.0 vs 1e-15 / 1e-20)
func TestCE17_RateStatsAndDriftScaleInvariance(t *testing.T) {
	// 1. Rare-side symmetry on RateStats evaluation
	trials := uint64(1_000_000_000_000_000_000) // 1e18
	for _, hl := range []*float64{nil, Float64Ptr(3600.0)} {
		high, err := NewRateStatsState(nil, nil, hl)
		require.NoError(t, err)
		require.NoError(t, high.Observe(trials-1, trials, 0, nil, nil, nil))
		raw, err := EncodeFeature(high)
		require.NoError(t, err)
		dec, err := DecodeFeature(PrimitiveRateStats, raw)
		require.NoError(t, err)
		high = dec.(*RateStatsState)

		lower, err := high.EvaluateCounts("success", 0, 1, nil, DirectionLower)
		require.NoError(t, err)
		tail := lower.Metrics["tail_p_value"].(float64)
		assert.InDelta(t, 1.0, tail/2e-18, 1e-10)

		rareFail, err := high.EvaluateCounts("success", 999_999_999_999, 1_000_000_000_000, nil, DirectionLower)
		require.NoError(t, err)
		assert.Greater(t, rareFail.Score, 0.95)

		low, err := NewRateStatsState(nil, nil, hl)
		require.NoError(t, err)
		require.NoError(t, low.Observe(0, trials, 0, nil, nil, nil))
		rareSucc, err := low.EvaluateCounts("success", 1, 1_000_000_000_000, nil, DirectionUpper)
		require.NoError(t, err)
		assert.Greater(t, rareSucc.Score, 0.95)
	}

	// 2. RateStats drift symmetry at p ~ 0 vs p ~ 1 (even at trials = 1e19)
	for _, tr := range []uint64{1_000_000_000, 10_000_000_000_000_000_000} {
		makeRate := func(k uint64) *EntityState {
			e := NewEntityState("e")
			r := DefaultRateStatsState()
			require.NoError(t, r.Observe(k, tr, 0, nil, nil, nil))
			e.Features["r"] = r
			return e
		}
		dLow, err := ComputeDrift(ModelSpec{}, makeRate(0), makeRate(999), nil, 0)
		require.NoError(t, err)
		dHigh, err := ComputeDrift(ModelSpec{}, makeRate(tr), makeRate(tr-999), nil, 0)
		require.NoError(t, err)
		assert.Greater(t, dLow.OverallDriftScore, 0.0)
		assert.InDelta(t, 1.0, dHigh.OverallDriftScore/dLow.OverallDriftScore, 1e-12)
		w1 := *dHigh.Features["r"].Wasserstein1
		assert.InDelta(t, 999.0, w1*(float64(tr)+2.0), 1e-10)
	}

	// 3. RollingWindow drift unit-scale invariance (1.0 vs 1e-15)
	evalWinDrift := func(scale float64) float64 {
		wl, err := NewRollingWindowState(60, 12)
		require.NoError(t, err)
		wr, err := NewRollingWindowState(60, 12)
		require.NoError(t, err)
		for i := int64(0); i < 4; i++ {
			require.NoError(t, wl.Observe(1.0*scale, i*60000))
			require.NoError(t, wr.Observe(1000.0*scale, i*60000))
		}
		el := NewEntityState("l")
		er := NewEntityState("r")
		el.Features["w"] = wl
		er.Features["w"] = wr
		rep, err := ComputeDrift(ModelSpec{}, el, er, nil, 0)
		require.NoError(t, err)
		return rep.OverallDriftScore
	}
	assert.InDelta(t, evalWinDrift(1.0), evalWinDrift(1e-15), 1e-6)

	// 4. NumericStats drift unit-scale invariance (1.0 vs 1e-20)
	evalNumDrift := func(scale float64) float64 {
		mk := func(center float64) *EntityState {
			s := &NumericStatsState{}
			for _, x := range []float64{-1, 0, 1} {
				require.NoError(t, s.Observe((center+x)*scale, 0))
			}
			e := NewEntityState("e")
			e.Features["x"] = s
			return e
		}
		rep, err := ComputeDrift(ModelSpec{}, mk(0), mk(2), nil, 0)
		require.NoError(t, err)
		return rep.OverallDriftScore
	}
	assert.InDelta(t, evalNumDrift(1.0), evalNumDrift(1e-20), 1e-12)
}

// TestCE28_UpdateGateOnlineVsDryRunIdentical verifies CE-28:
// Engine.DryRun and Engine.EvalAndUpdate share the single EvaluateUpdateGate path
// and return identical Gated, WindowOnly, Learning, and Score decisions across all scenarios.
func TestCE28_UpdateGateOnlineVsDryRunIdentical(t *testing.T) {
	spec := ModelSpec{
		Name: "m_ce28",
		Features: map[string]FeatureSpec{
			"f_mature": {Type: PrimitiveNumericStats, MinSamples: Uint64Ptr(3)},
			"f_cold":   {Type: PrimitiveNumericStats, MinSamples: Uint64Ptr(20)},
			"f_win":    {Type: PrimitiveRollingWindow, GateBehavior: GateWindowOnly},
		},
		UpdateGate: &UpdateGateSpec{
			MaxAnomalyScore: 0.2,
			ColdBypass:      true,
		},
	}
	eng := NewEngine()
	ent := NewEntityState("u1")
	t0 := int64(1_700_000_000_000)
	for i := int64(0); i < 10; i++ {
		ops := map[string]FeatureOp{
			"f_mature": ObserveNumericOp(10.0 + float64(i%2)),
			"f_win":    ObserveWindowOp(1.0),
		}
		if i < 2 {
			ops["f_cold"] = ObserveNumericOp(5.0)
		}
		require.NoError(t, ApplyFeatureOps(ent, ops, t0+i*300_000, spec))
	}

	scenarios := []EvalUpdateRequest{
		// Normal in-distribution update -> allowed
		{
			EntityKey:    "u1",
			EventTSMS:    t0 + 11*300_000,
			Observations: map[string]Observation{"f_mature": NumericObs(10.5)},
			Ops:          map[string]FeatureOp{"f_mature": ObserveNumericOp(10.5)},
		},
		// CE-28: Cold feature spike on mature entity -> gated
		{
			EntityKey:    "u1",
			EventTSMS:    t0 + 11*300_000,
			Observations: map[string]Observation{"f_cold": NumericObs(999999.0)},
			Ops:          map[string]FeatureOp{"f_cold": ObserveNumericOp(999999.0)},
		},
		// Spike with WindowOnly op -> gated + window_only
		{
			EntityKey:    "u1",
			EventTSMS:    t0 + 11*300_000,
			Observations: map[string]Observation{"f_mature": NumericObs(500.0), "f_win": NumericObs(50.0)},
			Ops:          map[string]FeatureOp{"f_mature": ObserveNumericOp(500.0), "f_win": ObserveWindowOp(50.0)},
		},
		// Unobserved feature injection -> gated, no window_only
		{
			EntityKey:    "u1",
			EventTSMS:    t0 + 11*300_000,
			Observations: map[string]Observation{"f_mature": NumericObs(10.5)},
			Ops:          map[string]FeatureOp{"f_new": ObserveNumericOp(1.0), "f_win": ObserveWindowOp(1.0)},
		},
		// Empty observations with meta mutation -> gated
		{
			EntityKey:       "u1",
			EventTSMS:       t0 + 11*300_000,
			HasMetaMutation: true,
		},
	}

	for idx, req := range scenarios {
		dryRes, _, err := eng.DryRun(spec, ent, req, nil)
		require.NoError(t, err, "scenario %d", idx)
		beforeSnap := ent.Clone()
		_, liveRes, err := eng.EvalAndUpdate(spec, ent.Clone(), req, nil)
		require.NoError(t, err, "scenario %d", idx)

		assert.Equal(t, liveRes.Gated, dryRes.Gated, "CE-28 scenario %d: Gated diverged", idx)
		assert.Equal(t, liveRes.WindowOnly, dryRes.WindowOnly, "CE-28 scenario %d: WindowOnly diverged", idx)
		assert.Equal(t, liveRes.Learning, dryRes.Learning, "CE-28 scenario %d: Learning diverged", idx)
		assert.InDelta(t, liveRes.Score, dryRes.Score, 1e-12, "CE-28 scenario %d: Score diverged", idx)
		assert.Equal(t, beforeSnap.Meta.Version, ent.Meta.Version, "DryRun must never mutate entity")
	}
}

// TestCE30_ResetOnMatureUnobservedFeatureBlockedByManifest verifies CE-30:
// Unobserved FeatureOp::Reset MUST be blocked on:
//
//	(A) an unloaded/raw mature feature known ONLY via EntityMeta.FeatureManifest (even under cold_bypass=true), AND
//	(B) a cold feature under cold_bypass=false.
func TestCE30_ResetOnMatureUnobservedFeatureBlockedByManifest(t *testing.T) {
	spec := ModelSpec{
		Name: "m_ce30",
		Features: map[string]FeatureSpec{
			"f_mature":     {Type: PrimitiveNumericStats, MinSamples: Uint64Ptr(3)},
			"f_mature_raw": {Type: PrimitiveNumericStats, MinSamples: Uint64Ptr(3)},
			"f_cold":       {Type: PrimitiveNumericStats, MinSamples: Uint64Ptr(20)},
		},
		UpdateGate: &UpdateGateSpec{
			MaxAnomalyScore: 0.2,
			ColdBypass:      true,
		},
	}
	eng := NewEngine()
	ent := NewEntityState("u1")
	t0 := int64(1_700_000_000_000)
	for i := int64(0); i < 10; i++ {
		ops := map[string]FeatureOp{
			"f_mature":     ObserveNumericOp(10.0 + float64(i%2)),
			"f_mature_raw": ObserveNumericOp(20.0 + float64(i%2)),
		}
		if i < 2 {
			ops["f_cold"] = ObserveNumericOp(5.0)
		}
		require.NoError(t, ApplyFeatureOps(ent, ops, t0+i*1000, spec))
	}

	// Simulate lazy/partial load: f_mature_raw is NOT in ent.Features, ONLY in ent.Meta.FeatureManifest!
	partial := ent.Clone()
	delete(partial.Features, "f_mature_raw")
	_, inLoaded := partial.Features["f_mature_raw"]
	require.False(t, inLoaded)
	_, inManifest := partial.Meta.FeatureManifest["f_mature_raw"]
	require.True(t, inManifest)

	// (A) Unobserved Reset on unloaded mature feature under cold_bypass=true MUST be blocked!
	afterA, resA, err := eng.EvalAndUpdate(spec, partial, EvalUpdateRequest{
		EntityKey:    "u1",
		EventTSMS:    t0 + 20000,
		Observations: map[string]Observation{"f_mature": NumericObs(10.5)},
		Ops:          map[string]FeatureOp{"f_mature_raw": ResetOp()},
	}, nil)
	require.NoError(t, err)
	assert.True(t, resA.Gated, "CE-30A: unobserved Reset on raw mature feature bypassed UpdateGate")
	assert.Equal(t, "G3_unobserved_non_cold_feature", resA.Metrics["gate_rule"])
	_, stillInManifest := afterA.Meta.FeatureManifest["f_mature_raw"]
	assert.True(t, stillInManifest, "CE-30A: blocked Reset must not remove manifest entry")

	// (B) Unobserved Reset on cold feature under cold_bypass=false MUST be blocked!
	strictSpec := spec
	strictSpec.UpdateGate = &UpdateGateSpec{MaxAnomalyScore: 0.2, ColdBypass: false}
	afterB, resB, err := eng.EvalAndUpdate(strictSpec, ent, EvalUpdateRequest{
		EntityKey:    "u1",
		EventTSMS:    t0 + 21000,
		Observations: map[string]Observation{"f_mature": NumericObs(10.5)},
		Ops:          map[string]FeatureOp{"f_cold": ResetOp()},
	}, nil)
	require.NoError(t, err)
	assert.True(t, resB.Gated, "CE-30B: unobserved Reset on cold feature bypassed strict cold_bypass=false gate")
	assert.NotNil(t, afterB.Features["f_cold"])
}

// TestU01_LazyDecayMaterializationAndBigTimeJump verifies U-1:
//   - CategoryFreq & PeriodicProfile lazy decay matches eager reference & materializes on MarshalJSON
//   - Strict (base * pendingScale) * elapsedFactor order preserves 2^-1000 across 200 + 1000 half-life jumps!
func TestU01_LazyDecayMaterializationAndBigTimeJump(t *testing.T) {
	// 1. CategoryFreq big time jump (200 half-lives + 1000 half-lives) on >16 entries
	cat, err := NewCategoryFreqState(32, nil, Float64Ptr(1.0))
	require.NoError(t, err)
	for n := 0; n < 17; n++ {
		require.NoError(t, cat.Observe(itoa(n), 1, nil, nil, nil, 0))
	}
	// +200 half-lives (200_000 ms)
	require.NoError(t, cat.Observe("0", 1, nil, nil, nil, 200_000))
	// Merge path
	merged, err := NewCategoryFreqState(32, nil, Float64Ptr(1.0))
	require.NoError(t, err)
	require.NoError(t, merged.Observe("1", 1, nil, nil, nil, 1_200_000))
	require.NoError(t, merged.MergeCategory(cat))
	// Direct observe path (+1000 more half-lives -> total 1200 half-lives)
	require.NoError(t, cat.Observe("1", 1, nil, nil, nil, 1_200_000))

	expected := math.Exp2(-1000)
	for name, res := range map[string]*CategoryFreqState{"observe": cat, "merge": merged} {
		prob := res.Probabilities()["0"]
		assert.InDelta(t, 1.0, prob/expected, 1e-10, "U-1 %s: got=%e want=%e", name, prob, expected)
	}

	// 2. CategoryFreq MarshalJSON materializes pendingDecayScale cleanly
	hl := 120.0
	lazyCat, err := NewCategoryFreqState(128, nil, Float64Ptr(hl))
	require.NoError(t, err)
	refWeights := make(map[string]float64)
	var refLastTS int64
	hasRefTS := false
	ts := int64(1_700_000_000_000)
	for step := 0; step < 60; step++ {
		ts += int64((step%7+1)*30) * 1000
		k := "k_" + itoa(step%25)
		cnt := uint64(step%4 + 1)
		require.NoError(t, lazyCat.Observe(k, cnt, nil, nil, Float64Ptr(hl), ts))
		if hasRefTS && ts > refLastTS {
			dt := float64(ts-refLastTS) / 1000.0
			f := math.Exp2(-dt / hl)
			for rk := range refWeights {
				refWeights[rk] *= f
			}
		}
		if !hasRefTS || ts > refLastTS {
			refLastTS = ts
			hasRefTS = true
		}
		refWeights[k] += float64(cnt)
	}
	wireBytes, err := json.Marshal(lazyCat)
	require.NoError(t, err)
	var reloadedCat CategoryFreqState
	require.NoError(t, json.Unmarshal(wireBytes, &reloadedCat))
	require.NoError(t, reloadedCat.Validate())
	for k, refW := range refWeights {
		gotW := reloadedCat.Entries[k].DecayedWeight
		relErr := math.Abs(gotW-refW) / math.Max(math.Abs(refW), 1e-12)
		assert.Less(t, relErr, 1e-9, "U-1 CategoryFreq wire JSON diverged for %s", k)
	}

	// 3. PeriodicProfile MarshalJSON materializes globalScale cleanly & preserves exact evaluation
	per, err := NewPeriodicProfileStateWithDecay(CycleWeekly168, 0, Float64Ptr(7200.0))
	require.NoError(t, err)
	pts := int64(1_700_000_000_000)
	for i := 0; i < 100; i++ {
		pts += int64((i%5+1)*1800) * 1000
		require.NoError(t, per.Observe(float64(i%10)-5.0, pts))
	}
	perWire, err := json.Marshal(per)
	require.NoError(t, err)
	var perReloaded PeriodicProfileState
	require.NoError(t, json.Unmarshal(perWire, &perReloaded))
	require.NoError(t, perReloaded.Validate())
	for i := int64(0); i < 10; i++ {
		probeTS := pts + i*3_600_000
		e1, err := per.EvaluateValue("per", 100.0, probeTS, nil, DirectionBoth)
		require.NoError(t, err)
		e2, err := perReloaded.EvaluateValue("per", 100.0, probeTS, nil, DirectionBoth)
		require.NoError(t, err)
		assert.InDelta(t, e1.Score, e2.Score, 1e-9, "U-1 PeriodicProfile eval diverged after MarshalJSON")
	}
}

// TestWindowOnly_AttackBurstProtectsBaselineWhileCountingAttacks verifies WindowOnly:
// Under a gated attack burst:
//   - Normal features (e.g. NumericStats) are NOT poisoned
//   - RollingWindow and RollingDistinct with GateWindowOnly STILL record the attack burst in tainted active buckets
//   - Clean baseline averages and closed History remain completely unpolluted even after the tainted bucket slides out!
func TestWindowOnly_AttackBurstProtectsBaselineWhileCountingAttacks(t *testing.T) {
	spec := ModelSpec{
		Name: "m_window_only",
		Features: map[string]FeatureSpec{
			"bytes":  {Type: PrimitiveNumericStats, MinSamples: Uint64Ptr(5)},
			"req_w":  {Type: PrimitiveRollingWindow, BucketSecs: Uint64Ptr(300), NumBuckets: IntPtr(4), GateBehavior: GateWindowOnly},
			"fanout": {Type: PrimitiveRollingDistinct, BucketSecs: Uint64Ptr(300), NumBuckets: IntPtr(2), ExactThreshold: IntPtr(16), Precision: Uint8Ptr(8), GateBehavior: GateWindowOnly},
		},
		UpdateGate: &UpdateGateSpec{
			MaxAnomalyScore: 0.50,
			ColdBypass:      true,
		},
	}
	eng := NewEngine()
	ent := NewEntityState("host-1")
	t0 := int64(1_700_000_000_000)

	// Train 6 clean buckets (each bucket: bytes~100, req_w=2, fanout=1 buyer)
	for b := int64(0); b < 6; b++ {
		ts := t0 + b*300_000
		var err error
		ent, _, err = eng.EvalAndUpdate(spec, ent, EvalUpdateRequest{
			EntityKey: "host-1",
			EventTSMS: ts,
			Observations: map[string]Observation{
				"bytes":  NumericObs(100.0 + float64(b%2)),
				"req_w":  NumericObs(2.0),
				"fanout": CategoryObs("buyer:normal"),
			},
			Ops: map[string]FeatureOp{
				"bytes":  ObserveNumericOp(100.0 + float64(b%2)),
				"req_w":  ObserveWindowOp(2.0),
				"fanout": ObserveRollingDistinctOp("buyer:normal"),
			},
		}, nil)
		require.NoError(t, err)
	}
	cleanBytesMean := ent.Features["bytes"].(*NumericStatsState).Mean
	cleanBytesCount := ent.Features["bytes"].SampleCount()

	// Inject attack burst in bucket 6: huge bytes=100000 + 10 distinct attacker targets + req_w=50 each
	attackTS := t0 + 6*300_000
	for i := 0; i < 10; i++ {
		var res *EvalResult
		var err error
		ent, res, err = eng.EvalAndUpdate(spec, ent, EvalUpdateRequest{
			EntityKey: "host-1",
			EventTSMS: attackTS + int64(i)*1000,
			Observations: map[string]Observation{
				"bytes":  NumericObs(100000.0),
				"req_w":  NumericObs(50.0),
				"fanout": CategoryObs("attacker:" + itoa(i)),
			},
			Ops: map[string]FeatureOp{
				"bytes":  ObserveNumericOp(100000.0),
				"req_w":  ObserveWindowOp(50.0),
				"fanout": ObserveRollingDistinctOp("attacker:" + itoa(i)),
			},
		}, nil)
		require.NoError(t, err)
		assert.True(t, res.Gated)
		assert.True(t, res.WindowOnly)
		assert.Equal(t, "window_only", res.Learning)
	}

	// Normal baseline 'bytes' must be completely untouched!
	assert.Equal(t, cleanBytesCount, ent.Features["bytes"].SampleCount())
	assert.Equal(t, cleanBytesMean, ent.Features["bytes"].(*NumericStatsState).Mean)

	// WindowOnly features MUST count the attack burst in active totals while marking the bucket tainted!
	rw := ent.Features["req_w"].(*RollingWindowState)
	activeCnt, activeSum, _ := rw.ActiveTotals(attackTS)
	assert.GreaterOrEqual(t, activeSum, 500.0)
	assert.GreaterOrEqual(t, activeCnt, uint64(10))
	assert.True(t, rw.Buckets[rw.AlignBucketSec(attackTS)].Tainted)

	rd := ent.Features["fanout"].(*RollingDistinctState)
	assert.Equal(t, uint64(10), rd.CurrentBucketDistinct)
	assert.True(t, rd.Buckets[rd.AlignBucketSec(attackTS)].Tainted)

	// Slide 3 clean buckets forward so tainted bucket evicts from RollingDistinct: History must stay mean == 1.0, max == 1!
	for b := int64(7); b < 10; b++ {
		ts := t0 + b*300_000
		var err error
		ent, _, err = eng.EvalAndUpdate(spec, ent, EvalUpdateRequest{
			EntityKey: "host-1",
			EventTSMS: ts,
			Observations: map[string]Observation{
				"bytes":  NumericObs(100.5),
				"req_w":  NumericObs(2.0),
				"fanout": CategoryObs("buyer:normal"),
			},
			Ops: map[string]FeatureOp{
				"bytes":  ObserveNumericOp(100.5),
				"req_w":  ObserveWindowOp(2.0),
				"fanout": ObserveRollingDistinctOp("buyer:normal"),
			},
		}, nil)
		require.NoError(t, err)
	}
	rdAfter := ent.Features["fanout"].(*RollingDistinctState)
	assert.InDelta(t, 1.0, rdAfter.History.Mean, 1e-9, "tainted bucket must never pollute closed History")
	assert.Equal(t, uint64(1), rdAfter.History.Max)
}

// TestPeerFallback_EmpiricalBayesColdStartAndUnscorableZeroWeight verifies:
//   - ComputePeerRollup enforces minMembers >= 3 and deterministic N_max capping
//   - Unscorable primary entity (count < 3) receives entity_weight = 0.0 (100% peer score, zero dilution!)
//   - Cold/Warming entity blends smoothly with effShrinkK floor across ColdOnly / AlwaysBlend / DualMax
//   - RollingDistinct item projection evaluates primary's projected bucket distinctness against peer distribution
func TestPeerFallback_EmpiricalBayesColdStartAndUnscorableZeroWeight(t *testing.T) {
	spec := ModelSpec{
		Name: "m_peer",
		Features: map[string]FeatureSpec{
			"latency": {Type: PrimitiveNumericStats, MinSamples: Uint64Ptr(10)},
			"fanout":  {Type: PrimitiveRollingDistinct, BucketSecs: Uint64Ptr(300), NumBuckets: IntPtr(4), ExactThreshold: IntPtr(16), Precision: Uint8Ptr(8)},
		},
		PeerFallback: &PeerFallbackSpec{
			Order:                []string{"group:eng"},
			ShrinkageK:           0.5, // intentionally tiny to verify effShrinkK floor on Cold/unscorable!
			MinPeerSamples:       10,
			PeerBlendWeight:      0.4,
			Mode:                 PeerColdOnly,
			ExcludeCurrentEntity: true,
		},
		UpdateGate: &UpdateGateSpec{
			MaxAnomalyScore: 0.60,
			ColdBypass:      true,
		},
	}
	eng := NewEngine()
	t0 := int64(1_700_000_000_000)

	// Fewer than 3 members must fail ComputePeerRollup
	members := make([]*EntityState, 0, 5)
	for m := 0; m < 5; m++ {
		e := NewEntityState("user-" + itoa(m))
		for i := int64(0); i < 6; i++ {
			require.NoError(t, ApplyFeatureOps(e, map[string]FeatureOp{
				"latency": ObserveNumericOp(50.0 + float64(i%3)),
				"fanout":  ObserveRollingDistinctOp("dst_" + itoa(m)),
			}, t0+i*300_000, spec))
		}
		members = append(members, e)
	}
	_, _, err := eng.ComputePeerRollup(spec, "group:eng", members[:2], nil)
	assert.ErrorIs(t, err, ErrInsufficientRollupMembers)

	// Valid rollup with 5 members
	rollup, rep, err := eng.ComputePeerRollup(spec, "group:eng", members, &PeerRollupOptions{NowMS: t0})
	require.NoError(t, err)
	assert.Equal(t, 5, rep.IncludedMembers)
	assert.True(t, rollup.Meta.IsRollup)
	peers := func(k string) *EntityState {
		if k == "group:eng" {
			return rollup
		}
		return nil
	}

	// Unscorable primary entity (only 2 observations -> NumericStats count < 3)
	coldUser := NewEntityState("new-hire")
	require.NoError(t, ApplyFeatureOps(coldUser, map[string]FeatureOp{
		"latency": ObserveNumericOp(50.0),
		"fanout":  ObserveRollingDistinctOp("a1"),
	}, t0, spec))
	require.NoError(t, ApplyFeatureOps(coldUser, map[string]FeatureOp{
		"latency": ObserveNumericOp(51.0),
		"fanout":  ObserveRollingDistinctOp("a2"),
	}, t0+1000, spec))
	require.NoError(t, ApplyFeatureOps(coldUser, map[string]FeatureOp{
		"fanout": ObserveRollingDistinctOp("a3"),
	}, t0+2000, spec))
	require.NoError(t, ApplyFeatureOps(coldUser, map[string]FeatureOp{
		"fanout": ObserveRollingDistinctOp("a4"),
	}, t0+3000, spec))

	// Evaluate massive latency spike + 5th distinct item in same bucket -> w MUST be 0.0 (100% peer alert!)
	ev, err := eng.Evaluate(spec, coldUser, EvalRequest{
		EntityKey: "new-hire",
		EventTSMS: t0 + 4000,
		Observations: map[string]Observation{
			"latency": NumericObs(500.0),
			"fanout":  CategoryObs("a5"), // projects bucket distinct = 5 vs peer mean = 1.0!
		},
	}, peers)
	require.NoError(t, err)
	assert.Equal(t, "group:eng", ev.FallbackUsed)
	assert.Equal(t, 0.0, ev.Features["latency"].Metrics["entity_weight"], "unscorable primary must get w=0.0")
	assert.Greater(t, ev.Features["latency"].Score, 0.90)
	assert.Equal(t, 0.0, ev.Features["fanout"].Metrics["entity_weight"])
	assert.GreaterOrEqual(t, ev.Features["fanout"].Score, 0.85, "RollingDistinct item projection must flag 5x fanout against peer")

	// Because fallback was used, UpdateGate MUST block poisoning even on a Cold entity!
	_, gatedRes, err := eng.EvalAndUpdate(spec, coldUser, EvalUpdateRequest{
		EntityKey:    "new-hire",
		EventTSMS:    t0 + 4000,
		Observations: map[string]Observation{"latency": NumericObs(500.0)},
		Ops:          map[string]FeatureOp{"latency": ObserveNumericOp(500.0)},
	}, peers)
	require.NoError(t, err)
	assert.True(t, gatedRes.Gated)

	// Verify AlwaysBlend and DualMax on a mature entity (self score normal ~0, peer score high)
	matureUser := NewEntityState("veteran")
	for i := int64(0); i < 15; i++ {
		require.NoError(t, ApplyFeatureOps(matureUser, map[string]FeatureOp{
			"latency": ObserveNumericOp(500.0 + float64(i%3)), // entity's own normal is 500, peer normal is 50!
		}, t0+i*1000, spec))
	}
	blendSpec := spec
	blendSpec.PeerFallback = &PeerFallbackSpec{
		Order:           []string{"group:eng"},
		ShrinkageK:      10.0,
		PeerBlendWeight: 0.4,
		Mode:            PeerAlwaysBlend,
	}
	evBlend, err := eng.Evaluate(blendSpec, matureUser, EvalRequest{
		EntityKey:    "veteran",
		EventTSMS:    t0 + 20000,
		Observations: map[string]Observation{"latency": NumericObs(501.0)},
	}, peers)
	require.NoError(t, err)
	assert.InDelta(t, 0.6, evBlend.Features["latency"].Metrics["entity_weight"], 1e-9)
	assert.Greater(t, evBlend.Score, 0.35)

	dualSpec := spec
	dualSpec.PeerFallback = &PeerFallbackSpec{
		Order:           []string{"group:eng"},
		ShrinkageK:      10.0,
		PeerBlendWeight: 0.4,
		Mode:            PeerDualMax,
	}
	evDual, err := eng.Evaluate(dualSpec, matureUser, EvalRequest{
		EntityKey:    "veteran",
		EventTSMS:    t0 + 20000,
		Observations: map[string]Observation{"latency": NumericObs(501.0)},
	}, peers)
	require.NoError(t, err)
	assert.Equal(t, 1.0, evDual.Features["latency"].Metrics["entity_weight"])
	assert.GreaterOrEqual(t, evDual.Score, 0.35)
}

// TestQuota64KiB_FeatureAndRollingDistinctProductCap verifies:
//   - RollingDistinct rejects NumBuckets * max(ExactThreshold*8, 1<<Precision) > 24576
//   - CategoryFreq rejects MaxEntries > 256
//   - EncodeFeature / DecodeFeature enforces <= MaxFeatureBytes (64 KiB) with gzip envelope fallback
func TestQuota64KiB_FeatureAndRollingDistinctProductCap(t *testing.T) {
	// 1. RollingDistinct product cap: 72 * max(32*8, 1<<8) = 72 * 256 = 18432 <= 24576 (OK)
	_, err := NewRollingDistinctState(300, 72, 32, 8, nil)
	assert.NoError(t, err)
	// 72 * max(32*8, 1<<10) = 72 * 1024 = 73728 > 24576 (REJECTED)
	_, err = NewRollingDistinctState(300, 72, 32, 10, nil)
	assert.Error(t, err)
	// 32 * max(128*8, 1<<8) = 32 * 1024 = 32768 > 24576 (REJECTED)
	_, err = NewRollingDistinctState(300, 32, 128, 8, nil)
	assert.Error(t, err)
	// FeatureSpec validation also rejects product cap violation
	badSpec := FeatureSpec{
		Type:           PrimitiveRollingDistinct,
		NumBuckets:     IntPtr(48),
		ExactThreshold: IntPtr(32),
		Precision:      Uint8Ptr(10),
	}
	assert.Error(t, badSpec.Validate("rd_oversized"))

	// 2. CategoryFreq MaxEntries <= 256 cap
	_, err = NewCategoryFreqState(256, nil, nil)
	assert.NoError(t, err)
	_, err = NewCategoryFreqState(257, nil, nil)
	assert.Error(t, err)

	// 3. EncodeFeature gzip envelope when raw JSON > 64 KiB but gzipped <= 64 KiB
	// Build a valid 256-entry CategoryFreq with 240-byte repetitive keys (~80 KiB raw JSON, < 4 KiB gzipped)
	catCompressible, err := NewCategoryFreqState(256, nil, nil)
	require.NoError(t, err)
	pad := string(make([]byte, 230))
	padBytes := make([]byte, 230)
	for i := range padBytes {
		padBytes[i] = 'a'
	}
	pad = string(padBytes)
	for i := 0; i < 256; i++ {
		key := pad + "_" + itoa(i)
		require.NoError(t, catCompressible.Observe(key, uint64(i+1), nil, nil, nil, int64(i)*1000))
	}
	rawJSON, err := json.Marshal(catCompressible)
	require.NoError(t, err)
	assert.Greater(t, len(rawJSON), MaxFeatureBytes, "raw JSON should exceed 64 KiB to exercise gzip envelope")
	encoded, err := EncodeFeature(catCompressible)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(encoded), MaxFeatureBytes)
	assert.Equal(t, byte(0x1f), encoded[0])
	assert.Equal(t, byte(0x8b), encoded[1])
	decoded, err := DecodeFeature(PrimitiveCategoryFreq, encoded)
	require.NoError(t, err)
	assert.Equal(t, catCompressible.TotalCount, decoded.SampleCount())

	// 4. DecodeFeature rejects payload > MaxFeatureBytes
	oversized := make([]byte, MaxFeatureBytes+1)
	_, err = DecodeFeature(PrimitiveNumericStats, oversized)
	assert.ErrorIs(t, err, ErrFeatureQuotaExceeded)

	// 5. High-entropy incompressible 256-entry CategoryFreq (256 * 256 random hex bytes > 64KiB even if huge)
	// Verify EncodeFeature strictly enforces <= MaxFeatureBytes when compressed output exceeds 64 KiB:
	// Craft a valid-for-JSON test via high-entropy 512-byte keys (allowed by Validate() up to 512 bytes)
	catHuge := &CategoryFreqState{
		MaxEntries: 256,
		Entries:    make(map[string]*CategoryEntry, 256),
	}
	for i := 0; i < 256; i++ {
		rnd := make([]byte, 255)
		_, err := rand.Read(rnd)
		require.NoError(t, err)
		k := hex.EncodeToString(rnd) // 510 random hex chars -> incompressible ~130 KiB!
		catHuge.Entries[k] = &CategoryEntry{Count: 1, DecayedWeight: 1, FirstSeenMS: 1, LastSeenMS: 1}
		catHuge.TotalCount++
		catHuge.DistinctSeen++
	}
	require.NoError(t, catHuge.Validate())
	_, err = EncodeFeature(catHuge)
	assert.ErrorIs(t, err, ErrFeatureQuotaExceeded)
}

// TestDrift_PSI_JSD_W1_SymmetryAndIncompatibility verifies:
//   - Exact 1D Gaussian Wasserstein-1 values & symmetry drift(A, B) == drift(B, A)
//   - Base-2 JSD in [0, 1] and smoothed PSI symmetry on CategoryFreq & PeriodicProfile
//   - ChangePoint & RollingDistinct PSI/W1 symmetry
//   - Type mismatch, missing feature, and config mismatch return Status == "incompatible" with score 1.0
func TestDrift_PSI_JSD_W1_SymmetryAndIncompatibility(t *testing.T) {
	// 1. Exact 1D Gaussian Wasserstein-1 reference values + symmetry
	mkGauss := func(mean, sd float64) *EntityState {
		s := &NumericStatsState{}
		require.NoError(t, s.ObserveBatch(3, mean, 2.0*sd*sd, mean-sd, mean+sd, mean, 0))
		e := NewEntityState("g")
		e.Features["x"] = s
		return e
	}
	left := mkGauss(0.0, 1.0)
	for _, tc := range []struct {
		right    *EntityState
		expected float64
	}{
		{mkGauss(0.0, 1.0), 0.0},
		{mkGauss(2.0, 1.0), 2.0},
		{mkGauss(0.0, 2.0), 0.797_884_560_802_865_4},
		{mkGauss(1.0, 2.0), 1.166_630_941_175_372_6},
	} {
		ab, err := ComputeDrift(ModelSpec{}, left, tc.right, nil, 0)
		require.NoError(t, err)
		ba, err := ComputeDrift(ModelSpec{}, tc.right, left, nil, 0)
		require.NoError(t, err)
		assert.InDelta(t, tc.expected, *ab.Features["x"].Wasserstein1, 2e-7)
		assert.InDelta(t, *ab.Features["x"].Wasserstein1, *ba.Features["x"].Wasserstein1, 1e-12)
		assert.InDelta(t, *ab.Features["x"].PSI, *ba.Features["x"].PSI, 1e-12)
		assert.InDelta(t, ab.OverallDriftScore, ba.OverallDriftScore, 1e-12)
	}

	// 2. CategoryFreq base-2 JSD (disjoint => JSD == 1.0, identical => JSD == 0.0) & symmetry
	cA, _ := NewCategoryFreqState(16, nil, nil)
	cB, _ := NewCategoryFreqState(16, nil, nil)
	require.NoError(t, cA.Observe("US", 80, nil, nil, nil, 1000))
	require.NoError(t, cA.Observe("SG", 20, nil, nil, nil, 1000))
	require.NoError(t, cB.Observe("RU", 50, nil, nil, nil, 1000))
	require.NoError(t, cB.Observe("CN", 50, nil, nil, nil, 1000))
	eA := &EntityState{Features: map[string]FeatureState{"geo": cA}}
	eB := &EntityState{Features: map[string]FeatureState{"geo": cB}}
	dDisjAB, err := ComputeDrift(ModelSpec{}, eA, eB, nil, 0)
	require.NoError(t, err)
	dDisjBA, err := ComputeDrift(ModelSpec{}, eB, eA, nil, 0)
	require.NoError(t, err)
	assert.InDelta(t, 1.0, *dDisjAB.Features["geo"].JSD, 1e-9)
	assert.InDelta(t, *dDisjAB.Features["geo"].JSD, *dDisjBA.Features["geo"].JSD, 1e-12)
	assert.InDelta(t, *dDisjAB.Features["geo"].PSI, *dDisjBA.Features["geo"].PSI, 1e-12)

	dSame, err := ComputeDrift(ModelSpec{}, eA, eA, nil, 0)
	require.NoError(t, err)
	assert.Equal(t, 0.0, dSame.OverallDriftScore)
	assert.Equal(t, "stable", dSame.Status)

	// 3. PeriodicProfile JSD/PSI & cycle/timezone incompatibility
	p24, _ := NewPeriodicProfileState(CycleHourly24, 0)
	p48, _ := NewPeriodicProfileState(CycleWeekdayWeekend48, 0)
	require.NoError(t, p24.Observe(10, 0))
	require.NoError(t, p48.Observe(10, 0))
	dIncompatCycle, err := ComputeDrift(
		ModelSpec{},
		&EntityState{Features: map[string]FeatureState{"p": p24}},
		&EntityState{Features: map[string]FeatureState{"p": p48}},
		nil, 0,
	)
	require.NoError(t, err)
	assert.Equal(t, "incompatible", dIncompatCycle.Status)
	assert.Equal(t, "incompatible", dIncompatCycle.Features["p"].Status)
	assert.Equal(t, 1.0, dIncompatCycle.OverallDriftScore)
	assert.Equal(t, 1, dIncompatCycle.IncompatibleCount)

	// 4. Primitive type mismatch -> incompatible
	dTypeMismatch, err := ComputeDrift(
		ModelSpec{},
		&EntityState{Features: map[string]FeatureState{"f": cA}},
		&EntityState{Features: map[string]FeatureState{"f": left.Features["x"]}},
		nil, 0,
	)
	require.NoError(t, err)
	assert.Equal(t, "incompatible", dTypeMismatch.Status)
	assert.Equal(t, "incompatible", dTypeMismatch.Features["f"].Status)
	assert.Equal(t, 1.0, dTypeMismatch.OverallDriftScore)

	// 5. ChangePoint & RollingDistinct PSI/W1 symmetry + RollingDistinct config mismatch
	cpL, _ := NewChangePointState(0.5, 5.0, false)
	cpR, _ := NewChangePointState(0.5, 5.0, false)
	for i := int64(0); i < 10; i++ {
		_, _ = cpL.Observe(10.0+float64(i%3), i*1000, nil, nil, nil)
		_, _ = cpR.Observe(20.0+float64(i%3), i*1000, nil, nil, nil)
	}
	dCPAB, err := ComputeDrift(ModelSpec{}, &EntityState{Features: map[string]FeatureState{"cp": cpL}}, &EntityState{Features: map[string]FeatureState{"cp": cpR}}, nil, 0)
	require.NoError(t, err)
	dCPBA, err := ComputeDrift(ModelSpec{}, &EntityState{Features: map[string]FeatureState{"cp": cpR}}, &EntityState{Features: map[string]FeatureState{"cp": cpL}}, nil, 0)
	require.NoError(t, err)
	assert.InDelta(t, *dCPAB.Features["cp"].PSI, *dCPBA.Features["cp"].PSI, 1e-12)
	assert.InDelta(t, *dCPAB.Features["cp"].Wasserstein1, *dCPBA.Features["cp"].Wasserstein1, 1e-12)
	assert.InDelta(t, dCPAB.OverallDriftScore, dCPBA.OverallDriftScore, 1e-12)

	rdA, _ := NewRollingDistinctState(300, 4, 16, 8, nil)
	rdB, _ := NewRollingDistinctState(60, 4, 16, 8, nil)
	dRDIncompat, err := ComputeDrift(ModelSpec{}, &EntityState{Features: map[string]FeatureState{"rd": rdA}}, &EntityState{Features: map[string]FeatureState{"rd": rdB}}, nil, 0)
	require.NoError(t, err)
	assert.Equal(t, "incompatible", dRDIncompat.Status)
	assert.Equal(t, 1.0, dRDIncompat.OverallDriftScore)

	// 6. minSamples guard -> insufficient_samples
	dMin, err := ComputeDrift(ModelSpec{}, left, tcRight(mkGauss(10.0, 1.0)), nil, 10)
	require.NoError(t, err)
	assert.Equal(t, "insufficient_samples", dMin.Features["x"].Status)
	assert.Equal(t, 0.0, dMin.OverallDriftScore)
}

func tcRight(e *EntityState) *EntityState { return e }

// ============================================================================
// Codex #2 & Neon XHigh Parity Audit Regression Tests (P0 / P1 / P2)
// ============================================================================

// TestAudit_P0_1_DefaultAggregationMaxWithBoost verifies Codex P0-1 & Neon P2-5:
// ModelSpec defaults to AggMaxWithBoost (matching ModelKV Rust), while explicit AggMax is preserved.
func TestAudit_P0_1_DefaultAggregationMaxWithBoost(t *testing.T) {
	baseSpec := ModelSpec{
		Name: "m_p0_1",
		Features: map[string]FeatureSpec{
			"w1": {Type: PrimitiveRollingWindow, BucketSecs: Uint64Ptr(60), NumBuckets: IntPtr(6)},
			"w2": {Type: PrimitiveRollingWindow, BucketSecs: Uint64Ptr(60), NumBuckets: IntPtr(6)},
		},
		UpdateGate: &UpdateGateSpec{
			MaxAnomalyScore: 0.65,
			ColdBypass:      false,
		},
	}
	assert.Equal(t, AggMaxWithBoost, baseSpec.EffectiveAggregation())

	eng := NewEngine()
	ent := NewEntityState("u1")
	t0 := int64(1_700_000_000_000)
	// Build 2 clean historical buckets with value=1.0 on both w1 and w2 -> obs=3.0 gives ratio=3.0 => score=0.62 each.
	for b := int64(0); b < 2; b++ {
		require.NoError(t, ApplyFeatureOps(ent, map[string]FeatureOp{
			"w1": ObserveWindowOp(1.0),
			"w2": ObserveWindowOp(1.0),
		}, t0+b*60_000, baseSpec))
	}

	req := EvalUpdateRequest{
		EntityKey: "u1",
		EventTSMS: t0 + 3*60_000,
		Observations: map[string]Observation{
			"w1": NumericObs(3.0),
			"w2": NumericObs(3.0),
		},
		Ops: map[string]FeatureOp{
			"w1": ObserveWindowOp(3.0),
			"w2": ObserveWindowOp(3.0),
		},
	}

	// Default aggregation (AggMaxWithBoost): max(0.62, 0.62) + 0.08 = 0.70 > 0.65 -> blocked!
	_, resDefault, err := eng.EvalAndUpdate(baseSpec, ent.Clone(), req, nil)
	require.NoError(t, err)
	assert.InDelta(t, 0.70, resDefault.Score, 1e-12)
	assert.True(t, resDefault.Gated, "default AggMaxWithBoost must block score 0.70 > 0.65")
	assert.Equal(t, "blocked", resDefault.Learning)

	// Explicit AggMax: max(0.62, 0.62) = 0.62 <= 0.65 -> allowed!
	maxSpec := baseSpec
	maxSpec.Aggregation = AggMax
	assert.Equal(t, AggMax, maxSpec.EffectiveAggregation())
	_, resMax, err := eng.EvalAndUpdate(maxSpec, ent.Clone(), req, nil)
	require.NoError(t, err)
	assert.InDelta(t, 0.62, resMax.Score, 1e-12)
	assert.False(t, resMax.Gated, "explicit AggMax must allow score 0.62 <= 0.65")
	assert.Equal(t, "applied", resMax.Learning)
}

// TestAudit_P0_2_PeerFallbackErrorPropagation verifies Codex P0-2 & Neon P1-2:
// Peer fallback ONLY continues on ErrFeatureTypeMismatch and immediately returns real validation/evaluation errors.
func TestAudit_P0_2_PeerFallbackErrorPropagation(t *testing.T) {
	eng := NewEngine()
	spec := ModelSpec{
		Name: "m_p0_2",
		PeerFallback: &PeerFallbackSpec{
			Order: []string{"peer:rate"},
		},
		UpdateGate: &UpdateGateSpec{
			MaxAnomalyScore: 0.65,
			ColdBypass:      true,
		},
	}

	peerRate := NewEntityState("peer:rate")
	r := DefaultRateStatsState()
	require.NoError(t, r.Observe(50, 100, 1000, nil, nil, nil))
	peerRate.Features["f"] = r
	peerRate.SyncMeta(spec)

	peers := func(k string) *EntityState {
		if k == "peer:rate" {
			return peerRate
		}
		return nil
	}

	// NumericObs(1.1) against RateStats peer is out of [0, 1] -> MUST return error, NOT fall back to unknown/cold_bypass!
	ent, res, err := eng.EvalAndUpdate(spec, nil, EvalUpdateRequest{
		EntityKey:    "u_new",
		EventTSMS:    2000,
		Observations: map[string]Observation{"f": NumericObs(1.1)},
		Ops:          map[string]FeatureOp{"f": ObserveRateOp(1, 1)},
	}, peers)
	require.Error(t, err)
	assert.Nil(t, ent)
	assert.Nil(t, res)

	// Contrast: ErrFeatureTypeMismatch on peer1 MUST continue to peer2!
	peerCat := NewEntityState("peer:cat")
	cat, err := NewCategoryFreqState(16, nil, nil)
	require.NoError(t, err)
	require.NoError(t, cat.Observe("a", 20, nil, nil, nil, 1000))
	peerCat.Features["f"] = cat
	peerCat.SyncMeta(spec)

	peerNum := NewEntityState("peer:num")
	num := &NumericStatsState{}
	for i := 0; i < 10; i++ {
		require.NoError(t, num.Observe(10.0+float64(i%2), int64(i)*1000))
	}
	peerNum.Features["f"] = num
	peerNum.SyncMeta(spec)

	spec2 := ModelSpec{
		Name: "m_p0_2_mismatch",
		PeerFallback: &PeerFallbackSpec{
			Order: []string{"peer:cat", "peer:num"},
		},
	}
	peers2 := func(k string) *EntityState {
		switch k {
		case "peer:cat":
			return peerCat
		case "peer:num":
			return peerNum
		}
		return nil
	}
	ev, err := eng.Evaluate(spec2, nil, EvalRequest{
		EntityKey:    "u_new",
		EventTSMS:    20000,
		Observations: map[string]Observation{"f": NumericObs(50.0)},
	}, peers2)
	require.NoError(t, err)
	assert.Equal(t, "peer:num", ev.FallbackUsed)
	assert.Greater(t, ev.Score, 0.90)
}

// TestAudit_P0_3_DecodeNullRatePriorsAndDerivedCacheRefresh verifies Codex P0-3 & Neon P0-1:
//   - DecodeFeature rejects JSON null, arrays, primitives, and gzipped null
//   - RateStats omits priors -> defaults to Beta(1,1); explicit prior_alpha=0 -> rejected
//   - Tampered std_dev / posterior_mean / dense cardinality refreshed on DecodeFeature AND OpMergeState
func TestAudit_P0_3_DecodeNullRatePriorsAndDerivedCacheRefresh(t *testing.T) {
	// 1. Reject JSON null, arrays, primitives, and gzipped null
	var gzNull bytes.Buffer
	gw := gzip.NewWriter(&gzNull)
	_, err := gw.Write([]byte("null"))
	require.NoError(t, err)
	require.NoError(t, gw.Close())

	for _, bad := range [][]byte{
		[]byte("null"),
		[]byte("  null  "),
		[]byte("[]"),
		[]byte("123"),
		[]byte(`"hello"`),
		[]byte("   "),
		gzNull.Bytes(),
	} {
		_, err := DecodeFeature(PrimitiveNumericStats, bad)
		assert.Error(t, err, "DecodeFeature must reject payload %q", string(bad))
	}

	// 2. RateStats omitting priors decodes with Beta(1,1) and refreshed posterior caches
	decRate, err := DecodeFeature(PrimitiveRateStats, []byte(`{"successes": 5, "trials": 10}`))
	require.NoError(t, err)
	rs := decRate.(*RateStatsState)
	assert.Equal(t, DefaultPriorAlpha, rs.PriorAlpha)
	assert.Equal(t, DefaultPriorBeta, rs.PriorBeta)
	assert.InDelta(t, 0.5, rs.PosteriorMean, 1e-12)
	assert.InDelta(t, 0.5, rs.EmpiricalRate, 1e-12)
	assert.Greater(t, rs.PosteriorStd, 0.0)

	// Explicit prior=0 MUST still be rejected by Validate()
	_, err = DecodeFeature(PrimitiveRateStats, []byte(`{"successes": 5, "trials": 10, "prior_alpha": 0, "prior_beta": 1}`))
	assert.Error(t, err)
	_, err = DecodeFeature(PrimitiveRateStats, []byte(`{"successes": 5, "trials": 10, "prior_alpha": 0, "prior_beta": 0}`))
	assert.Error(t, err)

	// 3. Codex P0-3 exact repro: tampered NumericStats std_dev=100 refreshed to 1.0 on DecodeFeature AND OpMergeState
	tamperedNumJSON := []byte(`{"count":3,"mean":0,"m2":2,"std_dev":100,"min":-1,"max":1,"last_value":1,"last_ts_ms":0}`)
	decNum, err := DecodeFeature(PrimitiveNumericStats, tamperedNumJSON)
	require.NoError(t, err)
	ns := decNum.(*NumericStatsState)
	assert.InDelta(t, 1.0, ns.StdDev, 1e-12)
	evNum, err := ns.EvaluateValue("x", 3.0, nil, DirectionBoth)
	require.NoError(t, err)
	assert.InDelta(t, 1.0-math.Exp(-9.0/7.5), evNum.Score, 1e-9)

	// Same via OpMergeState when existing == nil
	tamperedInMem := &NumericStatsState{
		Count: 3, Mean: 0, M2: 2, StdDev: 100, Min: -1, Max: 1, LastValue: 1, LastTSMS: 0,
	}
	ent := NewEntityState("u1")
	require.NoError(t, ApplyFeatureOps(ent, map[string]FeatureOp{
		"x": MergeStateOp(tamperedInMem),
	}, 0, ModelSpec{}))
	assert.InDelta(t, 1.0, ent.Features["x"].(*NumericStatsState).StdDev, 1e-12)

	// 4. Tampered ChangePoint std_dev refreshed
	cpTampered, err := NewChangePointState(0.5, 5.0, false)
	require.NoError(t, err)
	cpTampered.Count = 5
	cpTampered.Mean = 0
	cpTampered.M2 = 4 // true std_dev = 1.0
	cpTampered.StdDev = 500.0
	cpRaw, err := EncodeFeature(cpTampered)
	require.NoError(t, err)
	decCP, err := DecodeFeature(PrimitiveChangePoint, cpRaw)
	require.NoError(t, err)
	assert.InDelta(t, 1.0, decCP.(*ChangePointState).StdDev, 1e-12)

	// 5. Tampered RollingDistinct dense bucket Cardinality refreshed on DecodeFeature AND OpMergeState
	rd, err := NewRollingDistinctState(60, 4, 8, 6, nil)
	require.NoError(t, err)
	for i := 0; i < 20; i++ {
		require.NoError(t, rd.Observe("item_"+itoa(i), 0))
	}
	trueCard := rd.Buckets[0].Cardinality
	require.Equal(t, BucketModeDense, rd.Buckets[0].Mode)
	rd.Buckets[0].Cardinality = 999999
	rd.BucketMean = 999999
	rdRaw, err := json.Marshal(rd)
	require.NoError(t, err)
	decRD, err := DecodeFeature(PrimitiveRollingDistinct, rdRaw)
	require.NoError(t, err)
	assert.Equal(t, trueCard, decRD.(*RollingDistinctState).Buckets[0].Cardinality)
	assert.InDelta(t, float64(trueCard), decRD.(*RollingDistinctState).BucketMean, 1e-9)

	entRD := NewEntityState("u_rd")
	require.NoError(t, ApplyFeatureOps(entRD, map[string]FeatureOp{
		"rd": MergeStateOp(rd),
	}, 0, ModelSpec{}))
	assert.Equal(t, trueCard, entRD.Features["rd"].(*RollingDistinctState).Buckets[0].Cardinality)
}

// TestAudit_P0_4_SymmetricEncodeDecode512KiBAndEscapedSize verifies Codex P0-4 & Neon P2-3:
//   - EncodeFeature rejects raw JSON > MaxDecompressedFeatureBytes (512 KiB) BEFORE gzipping
//   - CategoryFreqState.EstimatedBytes accounts for JSON string escaping
func TestAudit_P0_4_SymmetricEncodeDecode512KiBAndEscapedSize(t *testing.T) {
	// Codex P0-4 exact repro: 256 entries, each key = 400 NUL bytes + 3-digit index -> ~633 KB raw JSON, ~2.1 KB gzipped.
	cat := &CategoryFreqState{
		MaxEntries: 256,
		Entries:    make(map[string]*CategoryEntry, 256),
	}
	nulPrefix := strings.Repeat("\x00", 400)
	for i := 0; i < 256; i++ {
		k := nulPrefix + padInt(i, 3)
		cat.Entries[k] = &CategoryEntry{Count: 1, DecayedWeight: 1, FirstSeenMS: 1, LastSeenMS: 1}
		cat.TotalCount++
		cat.DistinctSeen++
	}
	require.NoError(t, cat.Validate())

	rawJSON, err := json.Marshal(cat)
	require.NoError(t, err)
	assert.Greater(t, len(rawJSON), MaxDecompressedFeatureBytes)
	assert.Greater(t, cat.EstimatedBytes(), MaxEntityBytes, "EstimatedBytes must account for \\u0000 escaping")

	_, err = EncodeFeature(cat)
	assert.ErrorIs(t, err, ErrFeatureQuotaExceeded, "EncodeFeature must reject >512 KiB raw JSON before gzipping")

	// EntityState.Validate must also reject due to escaped EstimatedBytes > 256 KiB
	ent := NewEntityState("u_bomb")
	ent.Features["cat"] = cat
	assert.ErrorIs(t, ent.Validate(), ErrEntityQuotaExceeded)
}

// TestAudit_NeonP0_2_MergeNilNoPanicAndMergeValidation verifies Neon P0-2:
//   - All 7 primitives handle Merge(nil) and typed nil without panicking (returning ErrFeatureTypeMismatch)
//   - MergeNumeric, MergeChangePoint, MergeWindow, MergeCategory validate both receiver and other
func TestAudit_NeonP0_2_MergeNilNoPanicAndMergeValidation(t *testing.T) {
	cp, _ := NewChangePointState(0.5, 5.0, false)
	rw, _ := NewRollingWindowState(60, 4)
	rd, _ := NewRollingDistinctState(60, 4, 8, 6, nil)
	per, _ := NewPeriodicProfileState(CycleHourly24, 0)
	cat, _ := NewCategoryFreqState(16, nil, nil)

	all := []FeatureState{
		&NumericStatsState{},
		DefaultRateStatsState(),
		cp,
		rw,
		rd,
		per,
		cat,
	}
	for _, st := range all {
		err := st.Merge(nil)
		assert.ErrorIs(t, err, ErrFeatureTypeMismatch, "%s.Merge(nil) must return ErrFeatureTypeMismatch without panicking", st.Type())
	}
	// Typed nil pointers passed as FeatureState must also never panic
	assert.ErrorIs(t, (&NumericStatsState{}).Merge((*NumericStatsState)(nil)), ErrFeatureTypeMismatch)
	assert.ErrorIs(t, DefaultRateStatsState().Merge((*RateStatsState)(nil)), ErrFeatureTypeMismatch)
	assert.ErrorIs(t, cp.Merge((*ChangePointState)(nil)), ErrFeatureTypeMismatch)
	assert.ErrorIs(t, rw.Merge((*RollingWindowState)(nil)), ErrFeatureTypeMismatch)
	assert.ErrorIs(t, rd.Merge((*RollingDistinctState)(nil)), ErrFeatureTypeMismatch)
	assert.ErrorIs(t, per.Merge((*PeriodicProfileState)(nil)), ErrFeatureTypeMismatch)
	assert.ErrorIs(t, cat.Merge((*CategoryFreqState)(nil)), ErrFeatureTypeMismatch)

	// MergeXxx must run Validate() on both receiver and other
	badNum := &NumericStatsState{Count: 1, Mean: math.NaN()}
	assert.Error(t, (&NumericStatsState{}).MergeNumeric(badNum))
	assert.Error(t, badNum.MergeNumeric(&NumericStatsState{}))

	badCP := &ChangePointState{DriftK: 0, ThresholdH: 5.0}
	assert.Error(t, cp.MergeChangePoint(badCP))
	assert.Error(t, badCP.MergeChangePoint(cp))

	badRW, _ := NewRollingWindowState(60, 4)
	badRW.Buckets[0] = nil
	assert.Error(t, rw.MergeWindow(badRW))
	assert.Error(t, badRW.MergeWindow(rw))

	badCat, _ := NewCategoryFreqState(16, nil, nil)
	badCat.Entries["k"] = nil
	assert.Error(t, cat.MergeCategory(badCat))
	assert.Error(t, badCat.MergeCategory(cat))
}

// TestAudit_P1_3_AtomicApplyFeatureOpsAndWindowOnlyOps verifies Codex P1-3 & Neon P0-3:
// Failed ops leave entity completely unchanged with zero partial writes and zero ghost features.
func TestAudit_P1_3_AtomicApplyFeatureOpsAndWindowOnlyOps(t *testing.T) {
	ent := NewEntityState("u1")
	err := ApplyFeatureOps(ent, map[string]FeatureOp{
		"a": ObserveNumericOp(1.0),
		"b": ObserveNumericOp(math.NaN()),
	}, 1000, ModelSpec{})
	require.Error(t, err)
	assert.Empty(t, ent.Features, "failed ApplyFeatureOps must not persist 'a' or ghost 'b'")
	assert.Empty(t, ent.Meta.FeatureManifest)

	// RollingDistinct invalid oversized item must not leave ghost feature
	err = ApplyFeatureOps(ent, map[string]FeatureOp{
		"rd": ObserveRollingDistinctOp(strings.Repeat("x", MaxItemStrLen+1)),
	}, 1000, ModelSpec{})
	require.Error(t, err)
	assert.Nil(t, ent.Features["rd"])

	// ApplyWindowOnlyOps atomicity: w1 valid, w2 invalid NaN -> entity untouched
	spec := ModelSpec{
		Features: map[string]FeatureSpec{
			"w1": {Type: PrimitiveRollingWindow, GateBehavior: GateWindowOnly},
			"w2": {Type: PrimitiveRollingWindow, GateBehavior: GateWindowOnly},
		},
	}
	applied, err := ApplyWindowOnlyOps(ent, map[string]FeatureOp{
		"w1": ObserveWindowOp(5.0),
		"w2": ObserveWindowOp(math.NaN()),
	}, 1000, spec)
	require.Error(t, err)
	assert.False(t, applied)
	assert.Empty(t, ent.Features, "failed ApplyWindowOnlyOps must not persist 'w1'")
}

// TestAudit_P1_1_P1_2_CategoryFreqDeterministicSumAndLegacyMerge verifies Codex P1-1 & P1-2:
//   - P1-1: Sorted key summation guarantees exact 0.01 probability & 0.45 score matching Rust BTreeMap
//   - P1-2: Legacy entry (Count=10, DecayedWeight=0) merged with (Count=3, DecayedWeight=3) yields weight 13 (not 16)
func TestAudit_P1_1_P1_2_CategoryFreqDeterministicSumAndLegacyMerge(t *testing.T) {
	// P1-1 exact numerical counterexample
	cat, err := NewCategoryFreqState(16, nil, Float64Ptr(1.0))
	require.NoError(t, err)
	cat.TotalCount = 302
	cat.DistinctSeen = 4
	cat.LastDecayTSMS = 1000
	tiny := 5.0 * math.Exp2(-48)
	cat.Entries["a"] = &CategoryEntry{Count: 297, DecayedWeight: 297.0, FirstSeenMS: 0, LastSeenMS: 1000}
	cat.Entries["b"] = &CategoryEntry{Count: 3, DecayedWeight: 3.0, FirstSeenMS: 0, LastSeenMS: 1000}
	cat.Entries["c"] = &CategoryEntry{Count: 1, DecayedWeight: tiny, FirstSeenMS: 0, LastSeenMS: 1000}
	cat.Entries["d"] = &CategoryEntry{Count: 1, DecayedWeight: tiny, FirstSeenMS: 0, LastSeenMS: 1000}

	for iter := 0; iter < 50; iter++ {
		ev := cat.EvaluateKey("cat", "b", 1000, nil)
		assert.Equal(t, 0.01, ev.Metrics["probability"], "iter %d: sorted summation must yield exact 0.01", iter)
		assert.Equal(t, 0.45, ev.Score, "iter %d: score must be deterministic 0.45 (not 0.72)", iter)
		probs := cat.Probabilities()
		assert.Equal(t, 0.01, probs["b"])
	}

	// P1-2 legacy merge weight bug
	left, err := NewCategoryFreqState(16, nil, nil)
	require.NoError(t, err)
	left.TotalCount = 10
	left.DistinctSeen = 1
	left.Entries["x"] = &CategoryEntry{Count: 10, DecayedWeight: 0.0, FirstSeenMS: 100, LastSeenMS: 100}

	right, err := NewCategoryFreqState(16, nil, nil)
	require.NoError(t, err)
	right.TotalCount = 3
	right.DistinctSeen = 1
	right.Entries["x"] = &CategoryEntry{Count: 3, DecayedWeight: 3.0, FirstSeenMS: 200, LastSeenMS: 200}

	require.NoError(t, left.MergeCategory(right))
	assert.Equal(t, uint64(13), left.Entries["x"].Count)
	assert.Equal(t, 13.0, left.Entries["x"].DecayedWeight, "P1-2: legacy merge weight must be 10+3=13, not 16")
}

// TestAudit_P1_4_P1_9_ResetUnderStrictSchemaAndUnloadedManifest verifies Codex P1-4, P1-9 & Neon P1-5.
func TestAudit_P1_4_P1_9_ResetUnderStrictSchemaAndUnloadedManifest(t *testing.T) {
	spec := ModelSpec{
		Name:         "m_strict",
		StrictSchema: true,
		Features: map[string]FeatureSpec{
			"declared": {Type: PrimitiveNumericStats},
		},
	}
	ent := NewEntityState("u1")
	require.NoError(t, ApplyFeatureOps(ent, map[string]FeatureOp{
		"declared": ObserveNumericOp(10.0),
	}, 1000, spec))
	// Manually attach a legacy undeclared feature
	legacy := &NumericStatsState{}
	require.NoError(t, legacy.Observe(5.0, 1000))
	ent.Features["legacy"] = legacy
	ent.SyncMeta(spec)

	// Non-reset op on undeclared feature still rejected under strict_schema
	err := ApplyFeatureOps(ent, map[string]FeatureOp{
		"legacy": ObserveNumericOp(6.0),
	}, 2000, spec)
	require.Error(t, err)

	// OpReset on undeclared legacy feature is ALLOWED under strict_schema!
	require.NoError(t, ApplyFeatureOps(ent, map[string]FeatureOp{
		"legacy": ResetOp(),
	}, 2000, spec))
	assert.Nil(t, ent.Features["legacy"])
	_, inManifest := ent.Meta.FeatureManifest["legacy"]
	assert.False(t, inManifest)

	// P1-9: Unloaded manifest feature protection
	partial := ent.Clone()
	delete(partial.Features, "declared") // present in FeatureManifest, absent in Features!
	eng := NewEngine()

	// Evaluate on unloaded manifest feature must error
	_, err = eng.Evaluate(spec, partial, EvalRequest{
		EntityKey:    "u1",
		EventTSMS:    3000,
		Observations: map[string]Observation{"declared": NumericObs(10.0)},
	}, nil)
	assert.ErrorIs(t, err, ErrUnloadedFeature)

	// Non-OpReset mutation on unloaded manifest feature must error (no silent history wipe!)
	err = ApplyFeatureOps(partial, map[string]FeatureOp{
		"declared": ObserveNumericOp(11.0),
	}, 3000, spec)
	assert.ErrorIs(t, err, ErrUnloadedFeature)

	// Explicit OpReset on unloaded manifest feature succeeds cleanly
	require.NoError(t, ApplyFeatureOps(partial, map[string]FeatureOp{
		"declared": ResetOp(),
	}, 3000, spec))
	_, stillInManifest := partial.Meta.FeatureManifest["declared"]
	assert.False(t, stillInManifest)
}

// TestAudit_P1_5_ExplicitZeroPeerBlendAndShrinkageK verifies Codex P1-5:
// Explicit 0.0 via pointer fields or JSON is preserved (PeerBlendWeight=0.0, ShrinkageK=0.0 -> 0.1).
func TestAudit_P1_5_ExplicitZeroPeerBlendAndShrinkageK(t *testing.T) {
	// Default (omitted) still returns DefaultPeerBlendWeight (0.35) & DefaultShrinkageK (10.0)
	def := &PeerFallbackSpec{Mode: PeerDualMax}
	assert.Equal(t, DefaultPeerBlendWeight, def.EffectivePeerBlendWeight())
	assert.Equal(t, DefaultShrinkageK, def.EffectiveShrinkageK())

	// Explicit 0 via pointer fields
	zeroFB := &PeerFallbackSpec{
		Order:              []string{"peer:g"},
		PeerBlendWeightPtr: Float64Ptr(0.0),
		ShrinkageKPtr:      Float64Ptr(0.0),
		Mode:               PeerDualMax,
	}
	assert.Equal(t, 0.0, zeroFB.EffectivePeerBlendWeight())
	assert.Equal(t, 0.1, zeroFB.EffectiveShrinkageK())

	// JSON unmarshal preserves explicit 0.0
	var decoded PeerFallbackSpec
	require.NoError(t, json.Unmarshal([]byte(`{"order":["peer:g"],"peer_blend_weight":0.0,"shrinkage_k":0.0,"mode":"dual_max"}`), &decoded))
	assert.Equal(t, 0.0, decoded.EffectivePeerBlendWeight())
	assert.Equal(t, 0.1, decoded.EffectiveShrinkageK())

	// End-to-end DualMax with mature primary score 0 and peer score ~1 -> explicit PeerBlendWeight=0 yields 0.0!
	spec := ModelSpec{
		Name:         "m_p1_5",
		Features:     map[string]FeatureSpec{"x": {Type: PrimitiveNumericStats, MinSamples: Uint64Ptr(5)}},
		PeerFallback: zeroFB,
	}
	primary := NewEntityState("u1")
	peer := NewEntityState("peer:g")
	for i := int64(0); i < 15; i++ {
		require.NoError(t, ApplyFeatureOps(primary, map[string]FeatureOp{"x": ObserveNumericOp(500.0 + float64(i%3))}, i*1000, spec))
		require.NoError(t, ApplyFeatureOps(peer, map[string]FeatureOp{"x": ObserveNumericOp(10.0 + float64(i%3))}, i*1000, spec))
	}
	eng := NewEngine()
	ev, err := eng.Evaluate(spec, primary, EvalRequest{
		EntityKey:    "u1",
		EventTSMS:    20000,
		Observations: map[string]Observation{"x": NumericObs(501.0)},
	}, func(k string) *EntityState {
		if k == "peer:g" {
			return peer
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 0.0, ev.Score, "explicit PeerBlendWeight=0.0 under DualMax must produce 0.0 (not 0.35)")
}

// TestAudit_P1_6_P1_7_ComputePeerRollupHardening verifies Codex P1-6, P1-7 & Neon P1-3:
//   - Rejects MaxMembers < 0 and MinMembers > MaxMembers
//   - Deduplicates by EntityKey & filters targetKey prefix / IsRollup / ExcludePrefixes BEFORE minMembers check
//   - Unbiased Murmur3 hash-ordered sampling eliminates lexicographic prefix bias
//   - Enforces MaxFeaturesPerEntity and runs rollup.Validate()
func TestAudit_P1_6_P1_7_ComputePeerRollupHardening(t *testing.T) {
	eng := NewEngine()
	spec := ModelSpec{Name: "m_rollup"}

	mkEnt := func(key string, val float64) *EntityState {
		e := NewEntityState(key)
		s := &NumericStatsState{}
		require.NoError(t, s.Observe(val, 1000))
		e.Features["x"] = s
		e.SyncMeta(spec)
		return e
	}

	m1 := mkEnt("u1", 10)
	m2 := mkEnt("u2", 20)
	m3 := mkEnt("u3", 30)

	// 1. MaxMembers < 0 and MinMembers > MaxMembers rejected
	_, _, err := eng.ComputePeerRollup(spec, "peer:g", []*EntityState{m1, m2, m3}, &PeerRollupOptions{MaxMembers: -1})
	assert.Error(t, err)
	_, _, err = eng.ComputePeerRollup(spec, "peer:g", []*EntityState{m1, m2, m3}, &PeerRollupOptions{MinMembers: 4, MaxMembers: 3})
	assert.Error(t, err)

	// 2. Duplicate entity passed 3 times deduplicates to 1 -> ErrInsufficientRollupMembers
	_, _, err = eng.ComputePeerRollup(spec, "peer:g", []*EntityState{m1, m1, m1}, nil)
	assert.ErrorIs(t, err, ErrInsufficientRollupMembers)

	// 3. Target key prefix & ExcludePrefixes filtered before minMembers check
	prefixed := mkEnt("peer:g:sub", 50)
	excluded := mkEnt("tmp_x", 50)
	_, _, err = eng.ComputePeerRollup(spec, "peer:g", []*EntityState{m1, m2, prefixed, excluded}, &PeerRollupOptions{
		ExcludePrefixes: []string{"tmp_"},
	})
	assert.ErrorIs(t, err, ErrInsufficientRollupMembers)

	// 4. Unbiased Murmur3 hash-ordered sampling: 4000 a_* (val=0) + 4000 z_* (val=100) capped at 4000 -> mean ~ 50!
	biased := make([]*EntityState, 0, 8000)
	for i := 0; i < 4000; i++ {
		biased = append(biased, mkEnt("a_"+padInt(i, 4), 0.0))
		biased = append(biased, mkEnt("z_"+padInt(i, 4), 100.0))
	}
	rollupUnbiased, rep, err := eng.ComputePeerRollup(spec, "peer:all", biased, &PeerRollupOptions{MaxMembers: 4000})
	require.NoError(t, err)
	assert.True(t, rep.Capped)
	assert.Equal(t, 4000, rep.IncludedMembers)
	mean := rollupUnbiased.Features["x"].(*NumericStatsState).Mean
	assert.Greater(t, mean, 45.0, "hash-ordered sampling must eliminate lexicographic a_* prefix bias (got %.2f)", mean)
	assert.Less(t, mean, 55.0, "hash-ordered sampling must stay balanced around 50 (got %.2f)", mean)

	// 5. 3 members with 100 disjoint features each (300 > 256) rejected by MaxFeaturesPerEntity!
	disjoint := make([]*EntityState, 3)
	for m := 0; m < 3; m++ {
		e := NewEntityState("d_" + itoa(m))
		for f := 0; f < 100; f++ {
			s := &NumericStatsState{}
			require.NoError(t, s.Observe(1.0, 1000))
			e.Features["f_"+itoa(m)+"_"+itoa(f)] = s
		}
		e.SyncMeta(spec)
		disjoint[m] = e
	}
	_, _, err = eng.ComputePeerRollup(spec, "peer:disjoint", disjoint, nil)
	assert.Error(t, err, "rollup with 300 disjoint features must fail MaxFeaturesPerEntity cap")
}

// TestAudit_P1_8_CountSum128BitOverflow verifies Codex P1-8 & Neon P2-2:
// MaxUint64 + 1 count sums overflow 64-bit saturating add and MUST be rejected by Validate().
func TestAudit_P1_8_CountSum128BitOverflow(t *testing.T) {
	cat, err := NewCategoryFreqState(16, nil, nil)
	require.NoError(t, err)
	cat.TotalCount = math.MaxUint64
	cat.Entries["a"] = &CategoryEntry{Count: math.MaxUint64, DecayedWeight: 1, FirstSeenMS: 1, LastSeenMS: 1}
	cat.Entries["b"] = &CategoryEntry{Count: 1, DecayedWeight: 1, FirstSeenMS: 1, LastSeenMS: 1}
	assert.Error(t, cat.Validate(), "CategoryFreq sum(entry.Count) = MaxUint64 + 1 > TotalCount must fail Validate()")

	per, err := NewPeriodicProfileState(CycleHourly24, 0)
	require.NoError(t, err)
	per.TotalCount = math.MaxUint64
	per.Slots[0].Count = math.MaxUint64
	per.Slots[1].Count = 1
	assert.Error(t, per.Validate(), "PeriodicProfile sum(slot.Count) = MaxUint64 + 1 > TotalCount must fail Validate()")
}

// TestAudit_NeonP1_1_CE28WindowOnlyOpKindParityAndEmptyBatchMismatch verifies Neon P1-1, P2-6 & Codex P2-2.
func TestAudit_NeonP1_1_CE28WindowOnlyOpKindParityAndEmptyBatchMismatch(t *testing.T) {
	spec := ModelSpec{
		Name: "m_ce28_opkind",
		Features: map[string]FeatureSpec{
			"num": {Type: PrimitiveNumericStats, MinSamples: Uint64Ptr(3)},
			"rd":  {Type: PrimitiveRollingDistinct, GateBehavior: GateWindowOnly},
		},
		UpdateGate: &UpdateGateSpec{
			MaxAnomalyScore: 0.2,
			ColdBypass:      false,
		},
	}
	eng := NewEngine()
	ent := NewEntityState("u1")
	t0 := int64(1_700_000_000_000)
	for i := int64(0); i < 6; i++ {
		require.NoError(t, ApplyFeatureOps(ent, map[string]FeatureOp{
			"num": ObserveNumericOp(10.0 + float64(i%2)),
			"rd":  ObserveRollingDistinctOp("a"),
		}, t0+i*300_000, spec))
	}

	// Blocked by high score on num; WindowOnly feature rd sends ResetOp or empty batch -> DryRun & EvalAndUpdate MUST BOTH report blocked (NOT window_only)!
	for _, op := range []FeatureOp{ResetOp(), ObserveRollingDistinctBatchOp(nil)} {
		req := EvalUpdateRequest{
			EntityKey:    "u1",
			EventTSMS:    t0 + 7*300_000,
			Observations: map[string]Observation{"num": NumericObs(9999.0), "rd": CategoryObs("a")},
			Ops:          map[string]FeatureOp{"num": ObserveNumericOp(9999.0), "rd": op},
		}
		dryRes, _, err := eng.DryRun(spec, ent, req, nil)
		require.NoError(t, err)
		_, liveRes, err := eng.EvalAndUpdate(spec, ent.Clone(), req, nil)
		require.NoError(t, err)
		assert.True(t, dryRes.Gated)
		assert.False(t, dryRes.WindowOnly)
		assert.Equal(t, "blocked", dryRes.Learning)
		assert.Equal(t, liveRes.WindowOnly, dryRes.WindowOnly)
		assert.Equal(t, liveRes.Learning, dryRes.Learning)
	}

	// Neon P2-6: empty ObserveRollingDistinctBatchOp on existing NumericStatsState MUST return ErrFeatureTypeMismatch!
	err := ApplyFeatureOps(ent.Clone(), map[string]FeatureOp{
		"num": ObserveRollingDistinctBatchOp(nil),
	}, t0+8*300_000, ModelSpec{})
	assert.ErrorIs(t, err, ErrFeatureTypeMismatch)
}

// TestAudit_NeonP1_4_ComputeDriftCompatAndValidateBeforeMinSamples verifies Neon P1-4 & P2-6.
func TestAudit_NeonP1_4_ComputeDriftCompatAndValidateBeforeMinSamples(t *testing.T) {
	num := &NumericStatsState{}
	require.NoError(t, num.Observe(1.0, 1000))
	cat, _ := NewCategoryFreqState(16, nil, nil)
	require.NoError(t, cat.Observe("a", 1, nil, nil, nil, 1000))

	// Type mismatch with count=1 < minSamples=10 -> MUST return incompatible (NOT insufficient_samples)!
	res, err := ComputeDrift(ModelSpec{},
		&EntityState{Features: map[string]FeatureState{"f": num}},
		&EntityState{Features: map[string]FeatureState{"f": cat}},
		nil, 10,
	)
	require.NoError(t, err)
	assert.Equal(t, "incompatible", res.Status)
	assert.Equal(t, "incompatible", res.Features["f"].Status)

	// Config mismatch with count=1 < minSamples=10 -> MUST return incompatible!
	w1, _ := NewRollingWindowState(60, 4)
	w2, _ := NewRollingWindowState(300, 4)
	require.NoError(t, w1.Observe(1.0, 1000))
	require.NoError(t, w2.Observe(1.0, 1000))
	resCfg, err := ComputeDrift(ModelSpec{},
		&EntityState{Features: map[string]FeatureState{"w": w1}},
		&EntityState{Features: map[string]FeatureState{"w": w2}},
		nil, 10,
	)
	require.NoError(t, err)
	assert.Equal(t, "incompatible", resCfg.Status)
	assert.Equal(t, "incompatible", resCfg.Features["w"].Status)

	// Invalid state (NaN) with minSamples=10 -> MUST return validation error!
	badNum := &NumericStatsState{Count: 1, Mean: math.NaN()}
	_, err = ComputeDrift(ModelSpec{},
		&EntityState{Features: map[string]FeatureState{"f": badNum}},
		&EntityState{Features: map[string]FeatureState{"f": num}},
		nil, 10,
	)
	assert.Error(t, err)
}

// TestAudit_P2_1_EpochZeroAndNegativeTimestamps verifies Neon P1-6 & Codex P2-1.
func TestAudit_P2_1_EpochZeroAndNegativeTimestamps(t *testing.T) {
	eng := NewEngine()
	spec := ModelSpec{Name: "m_ts"}

	// First event at Unix epoch 0, second at 1000 -> FirstSeenMS must stay 0!
	ent, _, err := eng.EvalAndUpdate(spec, nil, EvalUpdateRequest{
		EntityKey: "epoch0",
		EventTSMS: 0,
		Ops:       map[string]FeatureOp{"x": ObserveNumericOp(1.0)},
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(0), ent.Meta.FirstSeenMS)
	assert.Equal(t, int64(0), ent.Meta.LastSeenMS)

	ent, _, err = eng.EvalAndUpdate(spec, ent, EvalUpdateRequest{
		EntityKey: "epoch0",
		EventTSMS: 1000,
		Ops:       map[string]FeatureOp{"x": ObserveNumericOp(2.0)},
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(0), ent.Meta.FirstSeenMS, "FirstSeenMS=0 must not be overwritten by second event")
	assert.Equal(t, int64(1000), ent.Meta.LastSeenMS)

	// Negative timestamps on empty NewEntityState
	negEnt, _, err := eng.EvalAndUpdate(spec, NewEntityState("neg"), EvalUpdateRequest{
		EntityKey: "neg",
		EventTSMS: -5000,
		Ops:       map[string]FeatureOp{"x": ObserveNumericOp(1.0)},
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(-5000), negEnt.Meta.FirstSeenMS)
	assert.Equal(t, int64(-5000), negEnt.Meta.LastSeenMS)

	// ComputePeerRollup preserves epoch-0 FirstSeenMS from initialized member
	mA, _, err := eng.EvalAndUpdate(spec, nil, EvalUpdateRequest{
		EntityKey: "mA", EventTSMS: 0, Ops: map[string]FeatureOp{"x": ObserveNumericOp(1.0)},
	}, nil)
	require.NoError(t, err)
	mB, _, err := eng.EvalAndUpdate(spec, nil, EvalUpdateRequest{
		EntityKey: "mB", EventTSMS: 5000, Ops: map[string]FeatureOp{"x": ObserveNumericOp(2.0)},
	}, nil)
	require.NoError(t, err)
	mC, _, err := eng.EvalAndUpdate(spec, nil, EvalUpdateRequest{
		EntityKey: "mC", EventTSMS: 9000, Ops: map[string]FeatureOp{"x": ObserveNumericOp(3.0)},
	}, nil)
	require.NoError(t, err)
	rollup, _, err := eng.ComputePeerRollup(spec, "peer:ts", []*EntityState{mA, mB, mC}, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(0), rollup.Meta.FirstSeenMS)
	assert.Equal(t, int64(9000), rollup.Meta.LastSeenMS)
}

// TestAudit_P2_HLLBoundsJSONRateNoMutateRequestBoundsAndBatchDistinct covers Neon P2-1/P2-4, Codex P2-3/P2-4/P2-5,
// and ObsCategoryBatch / EvaluateBatch / ProjectBatchDistinct.
func TestAudit_P2_HLLBoundsJSONRateNoMutateRequestBoundsAndBatchDistinct(t *testing.T) {
	// 1. Codex P2-3: p=6 all registers=59 saturates cleanly to math.MaxUint64
	extreme := make([]byte, 64)
	for i := range extreme {
		extreme[i] = 59
	}
	assert.Equal(t, uint64(math.MaxUint64), EstimateHLLCardinality(extreme))

	// Neon P2-1: BuildRhoHist at p=16 (65536 zero registers) does not overflow uint16
	bigRegs := make([]byte, 1<<16)
	hist := BuildRhoHist(bigRegs)
	assert.Equal(t, uint32(65536), hist[0])

	// FoldHLLRegisters rejects out-of-range register (> (64-p)+1)
	badRegs := make([]byte, 64) // p=6 -> maxRho=59
	badRegs[0] = 60
	_, err := FoldHLLRegisters(badRegs, 4)
	assert.Error(t, err)

	// 2. DistinctBucket MarshalJSON emits required fields without omitempty & UnmarshalJSON does not mutate on error
	emptySparse := DistinctBucket{Mode: BucketModeSparse}
	sb, err := json.Marshal(emptySparse)
	require.NoError(t, err)
	assert.Contains(t, string(sb), `"hashes_hex":""`)

	zeroDense := DistinctBucket{Mode: BucketModeDense, Cardinality: 0, Registers: make([]byte, 64)}
	db, err := json.Marshal(zeroDense)
	require.NoError(t, err)
	assert.Contains(t, string(db), `"cardinality":0`)

	existing := DistinctBucket{Mode: BucketModeSparse, Count: 5, Hashes: []uint64{42}}
	assert.Error(t, json.Unmarshal([]byte(`{"mode":"sparse","hashes_hex":"zzzz"}`), &existing))
	assert.Equal(t, uint64(5), existing.Count, "failed DistinctBucket.UnmarshalJSON must not clobber receiver")
	assert.Equal(t, []uint64{42}, existing.Hashes)

	// Nil maps emit {} instead of null
	catNil := &CategoryFreqState{MaxEntries: 16}
	cb, err := json.Marshal(catNil)
	require.NoError(t, err)
	assert.Contains(t, string(cb), `"entries":{}`)

	rdNil := &RollingDistinctState{BucketSecs: 60, NumBuckets: 4, ExactThreshold: 8, Precision: 6}
	rdb, err := json.Marshal(rdNil)
	require.NoError(t, err)
	assert.Contains(t, string(rdb), `"buckets":{}`)

	rwNil := &RollingWindowState{BucketSecs: 60, NumBuckets: 4}
	rwb, err := json.Marshal(rwNil)
	require.NoError(t, err)
	assert.Contains(t, string(rwb), `"buckets":{}`)

	// 3. Codex P2-4: zero-value RateStatsState not mutated when Observe fails validation
	var zeroRate RateStatsState
	err = zeroRate.Observe(1, 2, 1000, Float64Ptr(-1.0), nil, nil)
	require.Error(t, err)
	assert.Equal(t, 0.0, zeroRate.PriorAlpha, "failed Observe must not mutate zero-value RateStatsState")
	assert.Equal(t, 0.0, zeroRate.PriorBeta)

	// 4. Codex P2-5: Request boundaries (EntityKey 1..=512, FallbackKeys <= 16, feature name validation)
	eng := NewEngine()
	_, err = eng.Evaluate(ModelSpec{}, nil, EvalRequest{EntityKey: ""}, nil)
	assert.Error(t, err)
	_, err = eng.Evaluate(ModelSpec{}, nil, EvalRequest{EntityKey: strings.Repeat("a", MaxEntityKeyBytes+1)}, nil)
	assert.Error(t, err)
	tooManyFallbacks := make([]string, MaxFallbackKeys+1)
	for i := range tooManyFallbacks {
		tooManyFallbacks[i] = "peer:" + itoa(i)
	}
	_, err = eng.Evaluate(ModelSpec{}, nil, EvalRequest{EntityKey: "u1", FallbackKeys: tooManyFallbacks}, nil)
	assert.Error(t, err)
	_, err = eng.Evaluate(ModelSpec{}, nil, EvalRequest{
		EntityKey:    "u1",
		Observations: map[string]Observation{"bad name!": NumericObs(1.0)},
	}, nil)
	assert.Error(t, err)

	// 5. ObsCategoryBatch + ProjectBatchDistinct + RollingDistinctState.EvaluateBatch (including sparse->dense promotion & peer fallback)
	rd, err := NewRollingDistinctState(300, 4, 8, 8, Float64Ptr(4.0))
	require.NoError(t, err)
	t0 := int64(1_700_000_000_000)
	// 5 clean historical buckets with 1 item each
	for b := int64(0); b < 5; b++ {
		require.NoError(t, rd.Observe("normal_item", t0+b*300_000))
	}
	batch := make([]string, 20)
	for i := range batch {
		batch[i] = "target_" + itoa(i)
	}
	// ProjectBatchDistinct MUST match post-ObserveBatch cardinality bit-for-bit across sparse->dense promotion!
	proj, err := rd.ProjectBatchDistinct(batch, t0+5*300_000)
	require.NoError(t, err)
	nextRD := rd.Clone().(*RollingDistinctState)
	require.NoError(t, nextRD.ObserveBatch(batch, t0+5*300_000))
	assert.Equal(t, nextRD.CurrentBucketDistinct, proj)

	// EvaluateBatch scores full projected count (20) vs baseline mean 1 -> high anomaly score (>= 0.85)!
	evBatch, err := rd.Evaluate("fanout", CategoryBatchObs(batch), t0+5*300_000, nil, DirectionUpper)
	require.NoError(t, err)
	assert.Equal(t, proj, evBatch.Metrics["projected_bucket_distinct"])
	assert.GreaterOrEqual(t, evBatch.Score, 0.85, "batch of 20 distinct items must score surge against baseline 1")

	// Peer fallback with ObsCategoryBatch on cold primary entity
	peerSummary, err := rd.IntoPeerSummary()
	require.NoError(t, err)
	peerEnt := NewEntityState("peer:g")
	peerEnt.Features["fanout"] = peerSummary
	peerEnt.SyncMeta(ModelSpec{})

	coldPrimary := NewEntityState("u_cold")
	coldRD, err := NewRollingDistinctState(300, 4, 8, 8, Float64Ptr(4.0))
	require.NoError(t, err)
	require.NoError(t, coldRD.Observe("pre_existing", t0+5*300_000))
	coldPrimary.Features["fanout"] = coldRD
	coldPrimary.SyncMeta(ModelSpec{})

	evPeerBatch, err := eng.Evaluate(ModelSpec{
		PeerFallback: &PeerFallbackSpec{Order: []string{"peer:g"}},
	}, coldPrimary, EvalRequest{
		EntityKey:    "u_cold",
		EventTSMS:    t0 + 5*300_000,
		Observations: map[string]Observation{"fanout": CategoryBatchObs(batch)},
	}, func(k string) *EntityState {
		if k == "peer:g" {
			return peerEnt
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, "peer:g", evPeerBatch.FallbackUsed)
	assert.GreaterOrEqual(t, evPeerBatch.Features["fanout"].Score, 0.85)
}
