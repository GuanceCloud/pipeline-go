package modeling

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ============================================================================
// 1. EMA Primitive Tests (ported from modelkv/src/primitives/ema.rs & mod.rs)
// ============================================================================

func TestEMA_LongHalfLifeMillisecondPrecision(t *testing.T) {
	halfLife := float64(MaxTTLSecs)
	ema, err := NewEmaState(0.0, halfLife, 0)
	require.NoError(t, err)
	require.NoError(t, ema.Update(1e12, nil, 1))
	// For x < 1e-12, 1 - exp(-x) agrees with x to 12 relative digits via -Expm1(-x).
	expected := 1e9 * math.Ln2 / halfLife
	assert.Less(t, math.Abs(ema.Value/expected-1.0), 1e-12, "ema.Value=%g expected=%g", ema.Value, expected)
}

func TestEMA_VarianceAndEvaluationUseUnroundedCenter(t *testing.T) {
	offset := 1e16
	ema, err := NewEmaState(offset, 1.0, 0)
	require.NoError(t, err)
	require.NoError(t, ema.Update(offset+2.0, nil, 1000))

	raw, err := EncodeFeature(ema)
	require.NoError(t, err)
	dec, err := DecodeFeature(PrimitiveEMA, raw)
	require.NoError(t, err)
	ema = dec.(*EmaState)

	require.NoError(t, ema.Update(offset+4.0, nil, 2000))
	assert.Equal(t, offset+2.0, ema.Value)
	assert.Equal(t, 2.75, ema.Variance)

	ev, err := ema.EvaluateValue("x", offset+4.0, 2000, nil)
	require.NoError(t, err)
	z := ev.Metrics["ema_z_score"].(float64)
	assert.Less(t, math.Abs(z-1.5/math.Sqrt(2.75)), 1e-15)
}

func TestEMA_OppositeSignsCancelLeavingPreviousResidual(t *testing.T) {
	ema, err := NewEmaState(1e16, 1.0, 0)
	require.NoError(t, err)
	require.NoError(t, ema.Update(1e16+2.0, nil, 1000))
	require.NoError(t, ema.Update(-1e16, nil, 2000))
	assert.Equal(t, 0.5, ema.Value)
}

func TestEMA_ContinuousTimeDecayIdleCapLateAndSameTS(t *testing.T) {
	// Exact 1 half-life (60s) -> alpha = 0.5 -> value moves halfway from 100 to 200 => 150.
	ema, err := NewEmaState(100.0, 60.0, 0)
	require.NoError(t, err)
	require.NoError(t, ema.Update(200.0, nil, 60_000))
	assert.InDelta(t, 150.0, ema.Value, 1e-6)
	assert.Greater(t, ema.StdDev, 0.0)

	// Huge idle gap (30 days): alpha capped at 0.95, var_alpha capped at 0.50 -> variance does NOT collapse to 0!
	emaGap, err := NewEmaState(100.0, 60.0, 0)
	require.NoError(t, err)
	require.NoError(t, emaGap.Update(120.0, nil, 60_000))
	require.NoError(t, emaGap.Update(110.0, nil, 120_000))
	require.Greater(t, emaGap.Variance, 0.0)
	require.NoError(t, emaGap.Update(115.0, nil, 120_000+30*86400*1000))
	assert.Greater(t, emaGap.Variance, 0.0, "idle gap must not collapse EMA variance to 0")
	assert.Greater(t, emaGap.StdDev, 0.0)

	// Late out-of-order event decayed by age cannot overwrite current moving average or move LastTSMS back.
	beforeVal := emaGap.Value
	beforeTS := emaGap.LastTSMS
	require.NoError(t, emaGap.Update(99999.0, nil, 0))
	assert.Equal(t, beforeTS, emaGap.LastTSMS)
	assert.InDelta(t, beforeVal, emaGap.Value, 1e-6)

	// Same-timestamp discrete smoothing.
	same, err := NewEmaState(10.0, 3600.0, 5000)
	require.NoError(t, err)
	require.NoError(t, same.Update(20.0, nil, 5000))
	assert.InDelta(t, 15.0, same.Value, 1e-12) // alpha = 1/2 = 0.5
	require.NoError(t, same.Update(30.0, nil, 5000))
	assert.InDelta(t, 20.0, same.Value, 1e-12) // alpha = 1/3

	// Directional scoring (Upper ignores low drop, Lower ignores high spike).
	evHighUpper, err := same.EvaluateWithDirection("e", 500.0, 6000, nil, DirectionUpper)
	require.NoError(t, err)
	evHighLower, err := same.EvaluateWithDirection("e", 500.0, 6000, nil, DirectionLower)
	require.NoError(t, err)
	assert.Greater(t, evHighUpper.Score, 0.9)
	assert.Equal(t, 0.0, evHighLower.Score)
}

func TestEMA_MergeKeepsOlderVarianceInBothOrders(t *testing.T) {
	scale := math.Ldexp(1.0, 30)
	old, err := NewEmaState(-scale, 1.0, 0)
	require.NoError(t, err)
	require.NoError(t, old.Update(scale, nil, 0))

	recent, err := NewEmaState(0.0, 1.0, 60_000)
	require.NoError(t, err)

	for _, pair := range [][2]*EmaState{
		{old.Clone().(*EmaState), recent},
		{recent.Clone().(*EmaState), old},
	} {
		left, right := pair[0], pair[1]
		require.NoError(t, left.Merge(right))
		// Two old observations with variance 2^60 and weight 2^-60 each.
		assert.Equal(t, 2.0, left.Variance)
		score, err := left.EvaluateValue("x", math.Sqrt2, 60_000, nil)
		require.NoError(t, err)
		assert.Equal(t, 1.0, score.Metrics["ema_z_score"])
	}

	// Different half_life_secs rejected on merge.
	otherHL, err := NewEmaState(1.0, 120.0, 0)
	require.NoError(t, err)
	assert.Error(t, old.Clone().(*EmaState).Merge(otherHL))
	assert.ErrorIs(t, old.Merge(nil), ErrFeatureTypeMismatch)
}

// ============================================================================
// 2. HyperLogLog Primitive Tests (ported from modelkv/src/primitives/hll.rs)
// ============================================================================

func TestHLL_RaisingRegisterCannotLowerEstimatedCardinality(t *testing.T) {
	regs := make([]byte, 256)
	for i := range regs {
		regs[i] = 1
	}
	regs[0] = 0
	before := EstimateHLLCardinality(regs)
	regs[0] = 1
	assert.GreaterOrEqual(t, EstimateHLLCardinality(regs), before)

	for p := MinHLLPrecision; p <= MaxHLLPrecision; p++ {
		hll, err := NewHyperLogLogState(p)
		require.NoError(t, err)
		limit := 4 << p
		if p >= 13 {
			// Keep test fast under -race while still exercising thousands of register transitions.
			limit = 8192
		}
		for i := 0; i < limit; i++ {
			prev := hll.Cardinality
			_, err := hll.Observe(fmt.Sprintf("item:%d", i))
			require.NoError(t, err)
			assert.GreaterOrEqual(t, hll.Cardinality, prev, "p=%d i=%d", p, i)
		}
	}
}

func TestHLL_HighCardinalityMergeAndWireCompat(t *testing.T) {
	h1, err := NewHyperLogLogState(10)
	require.NoError(t, err)
	h2, err := NewHyperLogLogState(10)
	require.NoError(t, err)

	batch1 := make([]string, 5000)
	for i := 0; i < 5000; i++ {
		batch1[i] = fmt.Sprintf("uri:/api/v1/item/%d", i)
	}
	batch2 := make([]string, 5000)
	for i := 0; i < 5000; i++ {
		batch2[i] = fmt.Sprintf("uri:/api/v1/item/%d", 2500+i)
	}

	require.NoError(t, h1.ObserveBatch(batch1))
	require.NoError(t, h2.ObserveBatch(batch2))

	assert.InDelta(t, 5000.0, float64(h1.Cardinality), 350.0, "h1 est=%d", h1.Cardinality)
	require.NoError(t, h1.Merge(h2))
	assert.InDelta(t, 7500.0, float64(h1.Cardinality), 450.0, "merged est=%d", h1.Cardinality)

	// Verify JSON serialization uses "registers_hex" and roundtrips cleanly.
	raw, err := EncodeFeature(h1)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	regsHex, ok := m["registers_hex"].(string)
	require.True(t, ok)
	assert.Equal(t, 2048, len(regsHex))

	dec, err := DecodeFeature(PrimitiveHyperLogLog, raw)
	require.NoError(t, err)
	rt := dec.(*HyperLogLogState)
	assert.Equal(t, h1.Cardinality, rt.Cardinality)
	assert.Equal(t, h1.Registers, rt.Registers)

	// Verify p=14 max JSON size stays well under 64 KiB quota.
	h14, err := NewHyperLogLogState(MaxHLLPrecision)
	require.NoError(t, err)
	require.NoError(t, h14.ObserveBatch(batch1[:500]))
	raw14, err := EncodeFeature(h14)
	require.NoError(t, err)
	assert.Less(t, len(raw14), MaxFeatureBytes, "p=14 JSON must stay well under 64 KiB")
	assert.Equal(t, byte('{'), raw14[0], "p=14 JSON fits uncompressed under 64 KiB")
}

func TestHLL_BufferedMergeAndValidation(t *testing.T) {
	a, _ := NewHyperLogLogState(10)
	b, _ := NewHyperLogLogState(10)
	c, _ := NewHyperLogLogState(10)
	mk := func(pfx string, start, end int) []string {
		out := make([]string, 0, end-start)
		for i := start; i < end; i++ {
			out = append(out, fmt.Sprintf("%s:%d", pfx, i))
		}
		return out
	}
	require.NoError(t, a.ObserveBatch(mk("a", 0, 1000)))
	require.NoError(t, b.ObserveBatch(mk("b", 500, 1500)))
	require.NoError(t, c.ObserveBatch(mk("c", 1000, 2500)))

	exact := a.Clone().(*HyperLogLogState)
	require.NoError(t, exact.MergeHLL(b))
	require.NoError(t, exact.MergeHLL(c))

	buffered := a.Clone().(*HyperLogLogState)
	require.NoError(t, buffered.MergeBuffered(b))
	require.NoError(t, buffered.MergeBuffered(c))
	buffered.FinalizeMerge()

	assert.Equal(t, exact.Cardinality, buffered.Cardinality)
	assert.Equal(t, exact.TotalObservations, buffered.TotalObservations)
	assert.Equal(t, exact.Registers, buffered.Registers)

	// Register exceeding max possible rho (64 - 10 + 1 = 55) must be rejected.
	bad, _ := NewHyperLogLogState(10)
	bad.Registers[0] = 60
	assert.Error(t, bad.Validate())

	// Same-precision Merge rejects mismatched precision; precision out of 8..=14 rejected.
	h8, _ := NewHyperLogLogState(8)
	assert.Error(t, a.Merge(h8))
	assert.ErrorIs(t, a.Merge(nil), ErrFeatureTypeMismatch)
	_, err := NewHyperLogLogState(7)
	assert.Error(t, err)
	_, err = NewHyperLogLogState(15)
	assert.Error(t, err)
}

func TestHLL_MixedPrecisionUnionMatchesDirectInsertion(t *testing.T) {
	items := make([]string, 2400)
	for i := range items {
		items[i] = fmt.Sprintf("union:%d", i)
	}
	for lowP := uint8(8); lowP < 14; lowP++ {
		direct, err := NewHyperLogLogState(lowP)
		require.NoError(t, err)
		require.NoError(t, direct.ObserveBatch(items))

		low, err := NewHyperLogLogState(lowP)
		require.NoError(t, err)
		require.NoError(t, low.ObserveBatch(items[:1600]))

		for highP := lowP + 1; highP <= 14; highP++ {
			high, err := NewHyperLogLogState(highP)
			require.NoError(t, err)
			require.NoError(t, high.ObserveBatch(items[800:]))

			for _, pair := range [][2]*HyperLogLogState{
				{low.Clone().(*HyperLogLogState), high},
				{high.Clone().(*HyperLogLogState), low},
			} {
				merged, src := pair[0], pair[1]
				require.NoError(t, merged.MergeUnionBuffered(src))
				merged.FinalizeMerge()
				assert.Equal(t, lowP, merged.Precision)
				assert.Equal(t, direct.Registers, merged.Registers)
				assert.Equal(t, direct.Cardinality, merged.Cardinality)
				assert.Equal(t, uint64(3200), merged.TotalObservations)
			}
		}
	}
}

// ============================================================================
// 3. ContextualNumeric Tests (ported from contextual.rs & CE-22)
// ============================================================================

func TestContextualNumeric_SeparatesCorpAndVPNAndUnseenNovelty(t *testing.T) {
	st, err := NewContextualNumericState(8, Float64Ptr(4.0), nil)
	require.NoError(t, err)
	t0 := int64(1_760_000_000_000)
	for i := int64(0); i < 20; i++ {
		j := 2.0
		if i%2 == 0 {
			j = -2.0
		}
		require.NoError(t, st.Observe("corp", 50.0+j, t0+i*1000, nil, nil))
		require.NoError(t, st.Observe("vpn", 500.0+10.0*j, t0+i*1000, nil, nil))
	}

	// 505 under vpn is normal; 500 under corp is an extreme spike.
	vpnOK, err := st.EvaluateContext("bytes_mb", "vpn", 505.0, Uint64Ptr(10), DirectionUpper)
	require.NoError(t, err)
	assert.Less(t, vpnOK.Score, 0.15, "vpnOK=%+v", vpnOK)
	assert.Equal(t, true, vpnOK.Metrics["context_seen"])

	corpSpike, err := st.EvaluateContext("bytes_mb", "corp", 500.0, Uint64Ptr(10), DirectionUpper)
	require.NoError(t, err)
	assert.Greater(t, corpSpike.Score, 0.95, "corpSpike=%+v", corpSpike)

	// Unseen context triggers >= 0.40 novelty signal when len(contexts) >= 2 && total_count >= 10.
	unseen, err := st.EvaluateContext("bytes_mb", "tor", 100.0, Uint64Ptr(10), DirectionUpper)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, unseen.Score, 0.40, "unseen=%+v", unseen)
	assert.Equal(t, false, unseen.Metrics["context_seen"])
	assert.Equal(t, uint64(0), unseen.EffectiveSamples)
	assert.True(t, unseen.Unscorable)

	// Atomic update-before-eviction: failing Observe (e.g. NaN or invalid decay change) must NOT evict!
	full, err := NewContextualNumericState(2, nil, nil)
	require.NoError(t, err)
	require.NoError(t, full.Observe("a", 10.0, t0, nil, nil))
	require.NoError(t, full.Observe("b", 20.0, t0+1000, nil, nil))
	assert.Error(t, full.Observe("c", math.NaN(), t0+2000, nil, nil))
	assert.Error(t, full.Observe("c", 30.0, t0+2000, nil, Float64Ptr(60.0))) // decay change after obs
	assert.Equal(t, uint64(0), full.EvictedContexts)
	assert.Contains(t, full.Contexts, "a")
	assert.Contains(t, full.Contexts, "b")
	assert.NotContains(t, full.Contexts, "c")

	// JSON roundtrip preserves exact global + contexts.
	raw, err := EncodeFeature(st)
	require.NoError(t, err)
	dec, err := DecodeFeature(PrimitiveContextualNumeric, raw)
	require.NoError(t, err)
	rt := dec.(*ContextualNumericState)
	assert.Equal(t, st.TotalCount, rt.TotalCount)
	assert.Equal(t, len(st.Contexts), len(rt.Contexts))
	assert.InDelta(t, st.Contexts["corp"].Mean, rt.Contexts["corp"].Mean, 1e-12)
}

func TestCE22_ContextualNumericLog2EvictionMonotonicAcrossExtremeAges(t *testing.T) {
	rng := rand.New(rand.NewSource(0x0805))
	for iter := 0; iter < 80; iter++ {
		halfLife := 10.0
		st, err := NewContextualNumericState(2, nil, Float64Ptr(halfLife))
		require.NoError(t, err)
		tOld := int64(1_000_000)
		gap1 := int64(1500+rng.Intn(1500)) * 10_000
		gap2 := int64(1500+rng.Intn(1500)) * 10_000
		tMid := tOld + gap1
		tNew := tMid + gap2

		require.NoError(t, st.Observe("zzz_old", 10.0, tOld, nil, Float64Ptr(halfLife)))
		require.NoError(t, st.Observe("aaa_newer", 20.0, tMid, nil, Float64Ptr(halfLife)))
		require.NoError(t, st.Observe("mmm_fresh", 30.0, tNew, nil, Float64Ptr(halfLife)))

		assert.Contains(t, st.Contexts, "aaa_newer", "CE-22 eviction inversion at iter=%d", iter)
		assert.Contains(t, st.Contexts, "mmm_fresh")
		assert.NotContains(t, st.Contexts, "zzz_old")
		assert.Equal(t, uint64(1), st.EvictedContexts)
	}
}

func TestContextualNumeric_MergeAndValidation(t *testing.T) {
	a, err := NewContextualNumericState(2, Float64Ptr(4.0), nil)
	require.NoError(t, err)
	b, err := NewContextualNumericState(2, Float64Ptr(4.0), nil)
	require.NoError(t, err)
	t0 := int64(1_700_000_000_000)

	for i := int64(0); i < 5; i++ {
		require.NoError(t, a.Observe("corp", 50.0+float64(i), t0+i*1000, nil, nil))
	}
	require.NoError(t, a.Observe("rare", 10.0, t0+5000, nil, nil))
	for i := int64(0); i < 4; i++ {
		require.NoError(t, b.Observe("vpn", 500.0+float64(i), t0+i*1000, nil, nil))
	}

	require.NoError(t, a.Merge(b))
	assert.Equal(t, uint64(10), a.TotalCount)
	assert.Equal(t, 2, len(a.Contexts))
	assert.Contains(t, a.Contexts, "corp")
	assert.Contains(t, a.Contexts, "vpn")
	assert.NotContains(t, a.Contexts, "rare", "lowest-count context must be evicted on merge")
	assert.Equal(t, uint64(1), a.EvictedContexts)
	require.NoError(t, a.Validate())

	// Merging mismatched decay_half_life_secs fails atomically.
	decayed, err := NewContextualNumericState(4, nil, Float64Ptr(60.0))
	require.NoError(t, err)
	require.NoError(t, decayed.Observe("corp", 1.0, t0, nil, nil))
	assert.Error(t, a.Merge(decayed))
	assert.ErrorIs(t, a.Merge(nil), ErrFeatureTypeMismatch)
}

// ============================================================================
// 4. Quantile T-Digest Tests (ported from quantile.rs & CE-8/13/13a/18)
// ============================================================================

func TestQuantile_RankBeyondRepeatedBoundIncludesBound(t *testing.T) {
	lower, err := NewQuantileState(64)
	require.NoError(t, err)
	upper, err := NewQuantileState(64)
	require.NoError(t, err)
	for i := 0; i < 10; i++ {
		lv := 100.0
		uv := 0.0
		if i < 9 {
			lv = 0.0
			uv = 100.0
		}
		require.NoError(t, lower.Observe(lv))
		require.NoError(t, upper.Observe(uv))
	}
	assert.Equal(t, 0.45, lower.CDF(0.0))
	assert.GreaterOrEqual(t, lower.CDF(1.0), 0.9)
	assert.Equal(t, 0.55, upper.CDF(100.0))
	assert.LessOrEqual(t, upper.CDF(99.0), 0.1+Float64Epsilon)

	small, err := NewQuantileState(64)
	require.NoError(t, err)
	require.NoError(t, small.Observe(2e-13))
	require.NoError(t, small.Observe(1e-13))
	assert.InDelta(t, 1.5e-13, small.P50, 1e-25)
	assert.InDelta(t, 0.3, small.CDF(1.1e-13), 1e-12)
}

func TestCE13a_QuantileEndpointsAndLightOutlierPreservation(t *testing.T) {
	// 1. Quantiles at the last centroid retain the observed endpoint.
	for _, tc := range []struct {
		n    int
		rank float64
	}{{5, 0.90}, {10, 0.95}, {50, 0.99}} {
		for _, maxV := range []float64{-1.0, 1.0} {
			st, err := NewQuantileState(64)
			require.NoError(t, err)
			vals := make([]float64, tc.n-1)
			for i := range vals {
				vals[i] = -math.Ldexp(1.0, 56)
			}
			require.NoError(t, st.ObserveBatch(vals))
			require.NoError(t, st.Observe(maxV))
			assert.Equal(t, maxV, st.Quantile(tc.rank))
			assert.LessOrEqual(t, st.P90, st.P95)
			assert.LessOrEqual(t, st.P95, st.P99)
			assert.LessOrEqual(t, st.P99, maxV)
			assert.Equal(t, st.Quantile(0.90), st.P90)
			assert.Equal(t, st.Quantile(0.95), st.P95)
			assert.Equal(t, st.Quantile(0.99), st.P99)
		}
	}

	// 2. Compressed quantile preserves the contribution of a light outlier (-2^56 + 2^56 zeros => -1.0).
	zeros, err := NewQuantileState(8)
	require.NoError(t, err)
	ones, err := NewQuantileState(8)
	require.NoError(t, err)
	require.NoError(t, zeros.Observe(0.0))
	require.NoError(t, ones.Observe(1.0))
	for i := 0; i < 56; i++ {
		require.NoError(t, zeros.MergeQuantile(zeros.Clone().(*QuantileState)))
	}
	for i := 0; i < 62; i++ {
		require.NoError(t, ones.MergeQuantile(ones.Clone().(*QuantileState)))
	}
	require.NoError(t, zeros.MergeQuantile(ones))

	outlier, err := NewQuantileState(8)
	require.NoError(t, err)
	require.NoError(t, outlier.Observe(-math.Ldexp(1.0, 56)))
	require.NoError(t, zeros.MergeQuantile(outlier))
	assert.Equal(t, -1.0, zeros.Quantile(0.5/65.0))
}

func TestQuantile_IndependentlyCompressedMergeByCount(t *testing.T) {
	heavy, err := NewQuantileState(64)
	require.NoError(t, err)
	light, err := NewQuantileState(64)
	require.NoError(t, err)
	require.NoError(t, heavy.Observe(0.0))
	require.NoError(t, light.Observe(100.0))
	for i := 0; i < 60; i++ {
		require.NoError(t, heavy.MergeQuantile(heavy.Clone().(*QuantileState)))
	}
	for i := 0; i < 57; i++ {
		require.NoError(t, light.MergeQuantile(light.Clone().(*QuantileState)))
	}
	require.NoError(t, heavy.MergeQuantile(light))
	assert.Equal(t, uint64((1<<60)+(1<<57)), heavy.Count)
	assert.Equal(t, 0.0, heavy.P50)
	assert.InDelta(t, 4.0/9.0, heavy.CDF(0.0), 1e-12)
}

func TestQuantile_RepeatedMinimumAndPercentilesAndLegacyCacheRefresh(t *testing.T) {
	values := []float64{0, 0, 0, 0, 0, 0, 0, 0, 0, 100}
	single, _ := NewQuantileState(64)
	for _, v := range values {
		require.NoError(t, single.Observe(v))
	}
	batch, _ := NewQuantileState(64)
	require.NoError(t, batch.ObserveBatch(values))
	merged, _ := NewQuantileState(64)
	require.NoError(t, merged.MergeQuantile(batch))

	assert.Equal(t, 0.0, single.P50)
	assert.Equal(t, 0.0, batch.P50)
	assert.Equal(t, 0.0, merged.P50)
	assert.Equal(t, 0.45, single.CDF(0.0))
	assert.Equal(t, 100.0, single.Quantile(1.0))

	// DecodeFeature refreshes tampered/legacy p50 back to 0.0.
	tampered := single.Clone().(*QuantileState)
	tampered.P50 = 10.0
	raw, err := json.Marshal(tampered)
	require.NoError(t, err)
	dec, err := DecodeFeature(PrimitiveQuantile, raw)
	require.NoError(t, err)
	assert.Equal(t, 0.0, dec.(*QuantileState).P50)

	// 1..=500 merged with 501..=1000 tracks percentiles accurately.
	q1, _ := NewQuantileState(64)
	q2, _ := NewQuantileState(64)
	for i := 1; i <= 500; i++ {
		require.NoError(t, q1.Observe(float64(i)))
	}
	for i := 501; i <= 1000; i++ {
		require.NoError(t, q2.Observe(float64(i)))
	}
	require.NoError(t, q1.Merge(q2))
	assert.Equal(t, uint64(1000), q1.Count)
	assert.InDelta(t, 500.0, q1.P50, 20.0)
	assert.InDelta(t, 950.0, q1.P95, 15.0)
	assert.InDelta(t, 990.0, q1.P99, 10.0)
	assert.Greater(t, q1.CDF(500.0), 0.45)
	assert.Less(t, q1.CDF(500.0), 0.55)
	assert.Greater(t, q1.CDF(995.0), 0.98)
}

func TestCE08_QuantileOvershootScaleInvariance(t *testing.T) {
	sample := []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	evalAt := func(scale float64) float64 {
		q, err := NewQuantileState(64)
		require.NoError(t, err)
		for _, x := range sample {
			require.NoError(t, q.Observe(x*scale))
		}
		ev, err := q.EvaluateWithDirection("q", 25.0*scale, nil, DirectionBoth)
		require.NoError(t, err)
		return ev.Score
	}
	s1 := evalAt(1.0)
	sTiny := evalAt(1e-9)
	sHuge := evalAt(1e9)
	assert.InDelta(t, s1, sTiny, 1e-9, "CE-8: s1=%g sTiny=%g", s1, sTiny)
	assert.InDelta(t, s1, sHuge, 1e-9, "CE-8: s1=%g sHuge=%g", s1, sHuge)
}

func TestCE13_QuantileCompressNeverOvershootsMax(t *testing.T) {
	q, err := NewQuantileState(8)
	require.NoError(t, err)
	big := float64(uint64(1) << 53) // 9007199254740992.0
	q.Count = (101 * (uint64(1) << 53)) + 1
	q.Min = -10.0
	q.Max = big + 2.0
	q.Centroids = []Centroid{
		{Mean: -10.0, Weight: 100.0 * big},
		{Mean: -1.0, Weight: 1.0},
		{Mean: big + 2.0, Weight: big},
	}
	q.Compress()
	for _, c := range q.Centroids {
		assert.GreaterOrEqual(t, c.Mean, q.Min, "CE-13 centroid mean escaped min")
		assert.LessOrEqual(t, c.Mean, q.Max, "CE-13 centroid mean escaped max")
	}
	assert.LessOrEqual(t, q.Quantile(0.999), q.Quantile(1.0), "CE-13 quantile monotonicity violated")
}

func TestCE18_QuantileCompressValidatedToleranceNeverPanics(t *testing.T) {
	rng := rand.New(rand.NewSource(0x0801))
	for iter := 0; iter < 200; iter++ {
		base := -1e6 + rng.Float64()*2e6
		span := rng.Float64() * 100.0
		minV := base
		maxV := base + span
		tol := 1e-6 * math.Max(math.Max(math.Abs(minV), math.Abs(maxV)), 1.0)
		c0 := minV - tol*rng.Float64()*0.9
		cLast := maxV + tol*rng.Float64()*0.9
		nC := 10 + rng.Intn(30)
		centroids := make([]Centroid, nC)
		var count uint64
		for i := 0; i < nC; i++ {
			frac := float64(i) / float64(nC-1)
			w := 1.0 + rng.Float64()*4.0
			centroids[i] = Centroid{Mean: c0 + (cLast-c0)*frac, Weight: w}
			count += uint64(w)
		}
		if count == 0 {
			count = 1
		}
		st := &QuantileState{
			MaxCentroids: 8,
			Count:        count,
			Min:          minV,
			Max:          maxV,
			P50:          (minV + maxV) * 0.5,
			P90:          maxV,
			P95:          maxV,
			P99:          maxV,
			Centroids:    centroids,
		}
		if st.Validate() == nil {
			for k := 0; k < 20; k++ {
				x := base - 50.0 + rng.Float64()*(span+100.0)
				require.NoError(t, st.Observe(x))
			}
			assert.LessOrEqual(t, st.Min, st.Max)
			assert.True(t, IsFinite(st.P50) && IsFinite(st.P99))
			for i := 1; i < len(st.Centroids); i++ {
				assert.LessOrEqual(t, st.Centroids[i-1].Mean, st.Centroids[i].Mean)
			}
		}
	}
}

// ============================================================================
// 5. Wave-2 Drift Parity, Scale Invariance, UpdateGate, Peer Fallback & Rollup
// ============================================================================

func TestWave2_StandardizedMetricsAndDriftScaleInvariance(t *testing.T) {
	// Ported from primitives/mod.rs and storage/drift.rs scale invariance tests.
	evalPair := func(scale float64) (emaEval, qEval *FeatureEval, emaDrift, qDrift *FeatureDrift) {
		build := func(shift float64) (*EmaState, *QuantileState) {
			ema, err := NewEmaState(shift*scale, 1.0, 0)
			require.NoError(t, err)
			q, err := NewQuantileState(64)
			require.NoError(t, err)
			for i := int64(0); i < 16; i++ {
				x := (float64(i%8) + shift) * scale
				require.NoError(t, ema.Update(x, nil, (i+1)*1000))
				require.NoError(t, q.Observe(x))
			}
			return ema, q
		}
		lEma, lQ := build(0.0)
		rEma, rQ := build(0.75)

		var err error
		emaEval, err = lEma.EvaluateValue("e", -3.0*scale, 18000, nil)
		require.NoError(t, err)
		qEval, err = lQ.EvaluateValue("q", 0.25*scale, nil)
		require.NoError(t, err)

		emaDrift = computePairDrift("e", lEma, rEma)
		qDrift = computePairDrift("q", lQ, rQ)
		return
	}

	e1, q1, ed1, qd1 := evalPair(1.0)
	eTiny, qTiny, edTiny, qdTiny := evalPair(1e-20)

	assert.InDelta(t, e1.Metrics["ema_z_score"].(float64), eTiny.Metrics["ema_z_score"].(float64), 1e-12)
	assert.InDelta(t, e1.Score, eTiny.Score, 1e-12)
	assert.InDelta(t, q1.Metrics["iqr_z_score"].(float64), qTiny.Metrics["iqr_z_score"].(float64), 1e-12)
	assert.InDelta(t, q1.Score, qTiny.Score, 1e-12)

	assert.InDelta(t, ed1.Metrics["mean_shift_sigma"].(float64), edTiny.Metrics["mean_shift_sigma"].(float64), 1e-12)
	assert.InDelta(t, ed1.DriftScore, edTiny.DriftScore, 1e-12)
	assert.InDelta(t, qd1.Metrics["relative_wasserstein_1"].(float64), qdTiny.Metrics["relative_wasserstein_1"].(float64), 1e-12)
	assert.InDelta(t, qd1.DriftScore, qdTiny.DriftScore, 1e-12)
}

func TestWave2_DriftParityAndSymmetry(t *testing.T) {
	// 1. HLL drift compares same items at common precision (p=8 vs p=14 -> drift == 0.0!).
	items := make([]string, 5000)
	for i := range items {
		items[i] = fmt.Sprintf("event:%d", i)
	}
	hLow, _ := NewHyperLogLogState(8)
	hHigh, _ := NewHyperLogLogState(14)
	require.NoError(t, hLow.ObserveBatch(items))
	require.NoError(t, hHigh.ObserveBatch(items))
	hDrift := computePairDrift("h", hLow, hHigh)
	assert.Equal(t, 0.0, hDrift.DriftScore, "same items across p=8 and p=14 must yield 0 drift")
	assert.Equal(t, "stable", hDrift.Status)
	assert.Equal(t, 8, hDrift.Metrics["precision"])

	// Different cardinalities -> significant drift & symmetric.
	hSmall, _ := NewHyperLogLogState(10)
	require.NoError(t, hSmall.ObserveBatch(items[:500]))
	dAB := computePairDrift("h", hSmall, hHigh)
	dBA := computePairDrift("h", hHigh, hSmall)
	assert.InDelta(t, dAB.DriftScore, dBA.DriftScore, 1e-12)
	assert.Greater(t, dAB.DriftScore, 0.8)
	assert.Equal(t, "significant_drift", dAB.Status)

	// 2. ContextualNumeric drift: detects pure traffic-mix shift (95% corp -> 95% vpn) & symmetric.
	t0 := int64(1_760_000_000_000)
	leftCN, _ := NewContextualNumericState(8, nil, nil)
	rightCN, _ := NewContextualNumericState(8, nil, nil)
	for i := int64(0); i < 95; i++ {
		require.NoError(t, leftCN.Observe("corp", 50.0+float64(i%3), t0+i*1000, nil, nil))
		require.NoError(t, rightCN.Observe("vpn", 500.0+float64(i%3), t0+i*1000, nil, nil))
	}
	for i := int64(0); i < 5; i++ {
		require.NoError(t, leftCN.Observe("vpn", 500.0+float64(i%3), t0+i*1000, nil, nil))
		require.NoError(t, rightCN.Observe("corp", 50.0+float64(i%3), t0+i*1000, nil, nil))
	}
	cnAB := computePairDrift("cn", leftCN, rightCN)
	cnBA := computePairDrift("cn", rightCN, leftCN)
	assert.InDelta(t, cnAB.DriftScore, cnBA.DriftScore, 1e-12)
	assert.Greater(t, cnAB.Metrics["context_share_jsd"].(float64), 0.5)
	assert.Equal(t, "significant_drift", cnAB.Status)

	// 3. Quantile drift: symmetric deciles drift(A, B) == drift(B, A).
	qA, _ := NewQuantileState(64)
	qB, _ := NewQuantileState(64)
	for i := 1; i <= 100; i++ {
		require.NoError(t, qA.Observe(float64(i)))
		require.NoError(t, qB.Observe(float64(i)+200.0))
	}
	qAB := computePairDrift("q", qA, qB)
	qBA := computePairDrift("q", qB, qA)
	assert.InDelta(t, qAB.DriftScore, qBA.DriftScore, 1e-12)
	assert.Greater(t, qAB.DriftScore, 0.5)
	assert.Equal(t, "significant_drift", qAB.Status)
	assert.NotNil(t, qAB.PSI)
	assert.NotNil(t, qAB.Wasserstein1)
}

func TestWave2_UpdateGateAntiPoisoningAndDryRunParity(t *testing.T) {
	spec := ModelSpec{
		Name:         "wave2_gate",
		StrictSchema: true,
		Features: map[string]FeatureSpec{
			"ema_lat":  {Type: PrimitiveEMA, HalfLifeSecs: Float64Ptr(60.0), MinSamples: Uint64Ptr(5)},
			"hll_ips":  {Type: PrimitiveHyperLogLog, Precision: Uint8Ptr(10), MinSamples: Uint64Ptr(5)},
			"ctx_mb":   {Type: PrimitiveContextualNumeric, MaxContexts: IntPtr(8), ClampSigma: Float64Ptr(4.0), MinSamples: Uint64Ptr(5)},
			"q_lat":    {Type: PrimitiveQuantile, MaxCentroids: IntPtr(64), MinSamples: Uint64Ptr(5)},
		},
		UpdateGate: &UpdateGateSpec{
			MaxAnomalyScore: 0.70,
			ColdBypass:      true,
		},
	}
	require.NoError(t, spec.Validate())
	eng := NewEngine()
	ent := NewEntityState("svc-a")
	t0 := int64(1_760_000_000_000)

	// Train clean baseline under ColdBypass (20 normal events).
	for i := int64(0); i < 20; i++ {
		v := 100.0 + float64(i%5)
		ctxName := "corp"
		if i%2 == 1 {
			ctxName = "vpn"
		}
		var err error
		var res *EvalResult
		ent, res, err = eng.EvalAndUpdate(spec, ent, EvalUpdateRequest{
			EntityKey: "svc-a",
			EventTSMS: t0 + i*15_000,
			Observations: map[string]Observation{
				"ema_lat": NumericObs(v),
				"hll_ips": CategoryObs(fmt.Sprintf("10.0.0.%d", i%3)),
				"ctx_mb":  ContextualObs(ctxName, v),
				"q_lat":   NumericObs(v),
			},
			Ops: map[string]FeatureOp{
				"ema_lat": UpdateEMAOp(v),
				"hll_ips": ObserveHLLOp(fmt.Sprintf("10.0.0.%d", i%3)),
				"ctx_mb":  ObserveContextualNumericOp(ctxName, v),
				"q_lat":   ObserveQuantileOp(v),
			},
		}, nil)
		require.NoError(t, err)
		assert.False(t, res.Gated, "clean event %d should not be gated", i)
		assert.Equal(t, "applied", res.Learning)
	}

	// Poisoning attempts on each primitive individually must be BLOCKED & match DryRun (CE-28)!
	cases := []struct {
		name string
		obs  map[string]Observation
		ops  map[string]FeatureOp
	}{
		{
			name: "ema_spike",
			obs:  map[string]Observation{"ema_lat": NumericObs(50000.0)},
			ops:  map[string]FeatureOp{"ema_lat": UpdateEMAOp(50000.0)},
		},
		{
			name: "contextual_corp_spike",
			obs:  map[string]Observation{"ctx_mb": ContextualObs("corp", 50000.0)},
			ops:  map[string]FeatureOp{"ctx_mb": ObserveContextualNumericOp("corp", 50000.0)},
		},
		{
			name: "quantile_single_outlier",
			obs:  map[string]Observation{"q_lat": NumericObs(50000.0)},
			ops:  map[string]FeatureOp{"q_lat": ObserveQuantileOp(50000.0)},
		},
		{
			name: "quantile_batch_hidden_outlier",
			obs:  map[string]Observation{"q_lat": NumericBatchObs([]float64{101.0, 102.0, 50000.0, 103.0})},
			ops:  map[string]FeatureOp{"q_lat": ObserveQuantileBatchOp([]float64{101.0, 102.0, 50000.0, 103.0})},
		},
	}

	for idx, tc := range cases {
		req := EvalUpdateRequest{
			EntityKey:    "svc-a",
			EventTSMS:    t0 + int64(30+idx)*15_000,
			Observations: tc.obs,
			Ops:          tc.ops,
		}
		dryRes, dryDec, err := eng.DryRun(spec, ent, req, nil)
		require.NoError(t, err)
		nextEnt, liveRes, err := eng.EvalAndUpdate(spec, ent, req, nil)
		require.NoError(t, err)

		assert.True(t, dryDec.Blocked, "%s: DryRun must block", tc.name)
		assert.Equal(t, dryRes.Gated, liveRes.Gated, "%s: CE-28 DryRun vs Live gated mismatch", tc.name)
		assert.Equal(t, dryRes.Learning, liveRes.Learning, "%s: CE-28 DryRun vs Live learning mismatch", tc.name)
		assert.InDelta(t, dryRes.Score, liveRes.Score, 1e-12)
		assert.Equal(t, ent.Meta.Version, nextEnt.Meta.Version, "%s: blocked write must not bump version", tc.name)
	}

	// Verify HLL gate blocks register advancement when MaxAnomalyScore < 0.45.
	hllStrictSpec := ModelSpec{
		Name: "hll_gate",
		Features: map[string]FeatureSpec{
			"hll_ips": {Type: PrimitiveHyperLogLog, Precision: Uint8Ptr(10), MinSamples: Uint64Ptr(5)},
		},
		UpdateGate: &UpdateGateSpec{MaxAnomalyScore: 0.40, ColdBypass: true},
	}
	// Find an item that advances a register on hll_ips.
	hllSt := ent.Features["hll_ips"].(*HyperLogLogState)
	var advancingItem string
	for i := 0; i < 1000; i++ {
		cand := fmt.Sprintf("novel-ip-%d", i)
		idx, rho := HLLHash64ToRegister(HLLHash64(cand), hllSt.Precision)
		if rho > hllSt.Registers[idx] {
			advancingItem = cand
			break
		}
	}
	require.NotEmpty(t, advancingItem)
	_, hllRes, err := eng.EvalAndUpdate(hllStrictSpec, ent, EvalUpdateRequest{
		EntityKey:    "svc-a",
		EventTSMS:    t0 + 99_000,
		Observations: map[string]Observation{"hll_ips": CategoryObs(advancingItem)},
		Ops:          map[string]FeatureOp{"hll_ips": ObserveHLLOp(advancingItem)},
	}, nil)
	require.NoError(t, err)
	assert.True(t, hllRes.Gated, "HLL register advance (0.45 > 0.40) must trigger UpdateGate")
}

func TestWave2_ContextualContextLevelPeerFallbackAndRollup(t *testing.T) {
	spec := ModelSpec{
		Name: "ctx_peer_model",
		Features: map[string]FeatureSpec{
			"bytes_mb": {Type: PrimitiveContextualNumeric, MaxContexts: IntPtr(4), Direction: DirectionUpper, MinSamples: Uint64Ptr(10)},
			"ema_ms":   {Type: PrimitiveEMA, HalfLifeSecs: Float64Ptr(60.0), MinSamples: Uint64Ptr(5)},
			"hll_uri":  {Type: PrimitiveHyperLogLog, Precision: Uint8Ptr(10), MinSamples: Uint64Ptr(5)},
			"q_ms":     {Type: PrimitiveQuantile, MaxCentroids: IntPtr(64), MinSamples: Uint64Ptr(5)},
		},
		PeerFallback: &PeerFallbackSpec{
			Order:          []string{"peer:dept:eng"},
			ShrinkageK:     10.0,
			Mode:           PeerColdOnly,
			MinPeerSamples: 5,
		},
		UpdateGate: &UpdateGateSpec{
			MaxAnomalyScore: 0.70,
			ColdBypass:      true,
		},
	}
	eng := NewEngine()
	t0 := int64(1_760_000_000_000)

	// Build 3 peer members with both "corp" (~50) and "vpn" (~500) baselines, plus mixed HLL precisions!
	members := make([]*EntityState, 3)
	for m := 0; m < 3; m++ {
		ent := NewEntityState(fmt.Sprintf("emp_%d", m))
		p := uint8(10 + m) // 10, 11, 12 -> mixed-precision HLL rollup!
		hll, err := NewHyperLogLogState(p)
		require.NoError(t, err)
		for i := int64(0); i < 15; i++ {
			j := 2.0
			if i%2 == 0 {
				j = -2.0
			}
			require.NoError(t, ApplyFeatureOps(ent, map[string]FeatureOp{
				"bytes_mb": ObserveContextualNumericOp("corp", 50.0+j),
				"ema_ms":   UpdateEMAOp(100.0 + j),
				"q_ms":     ObserveQuantileOp(100.0 + float64(i)),
			}, t0+i*1000, spec))
			require.NoError(t, ApplyFeatureOps(ent, map[string]FeatureOp{
				"bytes_mb": ObserveContextualNumericOp("vpn", 500.0+10.0*j),
			}, t0+i*1000+500, spec))
			_, err = hll.Observe(fmt.Sprintf("emp_%d_uri_%d", m, i))
			require.NoError(t, err)
		}
		ent.Features["hll_uri"] = hll
		ent.SyncMeta(spec)
		members[m] = ent
	}

	rollup, rep, err := eng.ComputePeerRollup(spec, "peer:dept:eng", members, &PeerRollupOptions{NowMS: t0 + 50_000})
	require.NoError(t, err)
	assert.Equal(t, 3, rep.IncludedMembers)
	assert.Equal(t, MaxAllowedContexts, rollup.Features["bytes_mb"].(*ContextualNumericState).MaxContexts, "rollup must widen max_contexts to 64")
	assert.Equal(t, uint8(10), rollup.Features["hll_uri"].(*HyperLogLogState).Precision, "mixed-precision HLL rollup folds to min precision")
	assert.Greater(t, rollup.Features["hll_uri"].(*HyperLogLogState).Cardinality, uint64(30))
	assert.Equal(t, uint64(45), rollup.Features["q_ms"].(*QuantileState).Count)
	assert.Equal(t, uint64(45), rollup.Features["ema_ms"].(*EmaState).Observations)

	// Alice has 20 "corp" observations (globally mature) but ZERO "vpn" observations!
	alice := NewEntityState("alice")
	for i := int64(0); i < 20; i++ {
		j := 2.0
		if i%2 == 0 {
			j = -2.0
		}
		require.NoError(t, ApplyFeatureOps(alice, map[string]FeatureOp{
			"bytes_mb": ObserveContextualNumericOp("corp", 50.0+j),
		}, t0+i*1000, spec))
	}

	peers := func(k string) *EntityState {
		if k == "peer:dept:eng" {
			return rollup
		}
		return nil
	}

	// Normal VPN value (505.0): without peer it would look like a huge spike vs Alice's global (mean=50)!
	// With context-level peer fallback, peer:dept:eng IS scorable for "vpn" -> entity_weight = 0.0 -> low score!
	evVpnNormal, err := eng.Evaluate(spec, alice, EvalRequest{
		EntityKey:    "alice",
		EventTSMS:    t0 + 60_000,
		Observations: map[string]Observation{"bytes_mb": ContextualObs("vpn", 505.0)},
	}, peers)
	require.NoError(t, err)
	assert.Equal(t, "peer:dept:eng", evVpnNormal.FallbackUsed)
	assert.Less(t, evVpnNormal.Score, 0.20, "normal VPN value must inherit peer vpn baseline, got %+v", evVpnNormal)
	assert.Equal(t, 0.0, evVpnNormal.Features["bytes_mb"].Metrics["entity_weight"])

	// Extreme VPN spike (5000.0): peer's vpn baseline flags it high -> UpdateGate blocks!
	_, evVpnSpike, err := eng.EvalAndUpdate(spec, alice, EvalUpdateRequest{
		EntityKey:    "alice",
		EventTSMS:    t0 + 61_000,
		Observations: map[string]Observation{"bytes_mb": ContextualObs("vpn", 5000.0)},
		Ops:          map[string]FeatureOp{"bytes_mb": ObserveContextualNumericOp("vpn", 5000.0)},
	}, peers)
	require.NoError(t, err)
	assert.True(t, evVpnSpike.Gated, "extreme VPN spike must be blocked via peer vpn baseline")
	assert.Greater(t, evVpnSpike.Score, 0.90)
}

func TestWave2_NewStateForSpecAndConcurrentRaceFree(t *testing.T) {
	specs := []FeatureSpec{
		{Type: PrimitiveEMA, HalfLifeSecs: Float64Ptr(120.0)},
		{Type: PrimitiveHyperLogLog, Precision: Uint8Ptr(11)},
		{Type: PrimitiveContextualNumeric, MaxContexts: IntPtr(12), ClampSigma: Float64Ptr(3.5), DecayHalfLifeSecs: Float64Ptr(300.0)},
		{Type: PrimitiveQuantile, MaxCentroids: IntPtr(32)},
	}
	states := make([]FeatureState, len(specs))
	for i, fs := range specs {
		st, err := NewStateForSpec(fs)
		require.NoError(t, err)
		require.NoError(t, st.Validate())
		states[i] = st
	}

	ema := states[0].(*EmaState)
	hll := states[1].(*HyperLogLogState)
	cn := states[2].(*ContextualNumericState)
	q := states[3].(*QuantileState)

	t0 := int64(1_760_000_000_000)
	for i := int64(0); i < 25; i++ {
		require.NoError(t, ema.Update(50.0+float64(i%5), nil, t0+i*1000))
		_, err := hll.Observe(fmt.Sprintf("k-%d", i))
		require.NoError(t, err)
		require.NoError(t, cn.Observe("corp", 50.0+float64(i%5), t0+i*1000, nil, nil))
		require.NoError(t, q.Observe(50.0+float64(i)))
	}

	// Concurrent read-only Evaluate + EncodeFeature under -race.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for k := 0; k < 25; k++ {
				_, err := ema.Evaluate("e", NumericObs(52.0+float64(id)), t0+30_000, nil, DirectionBoth)
				assert.NoError(t, err)
				_, err = hll.Evaluate("h", CategoryObs(fmt.Sprintf("probe-%d-%d", id, k)), t0+30_000, nil, DirectionBoth)
				assert.NoError(t, err)
				_, err = cn.Evaluate("c", ContextualObs("corp", 52.0+float64(id)), t0+30_000, nil, DirectionBoth)
				assert.NoError(t, err)
				_, err = q.Evaluate("q", NumericObs(60.0+float64(id)), t0+30_000, nil, DirectionBoth)
				assert.NoError(t, err)

				for _, st := range states {
					raw, err := EncodeFeature(st)
					assert.NoError(t, err)
					_, err = DecodeFeature(st.Type(), raw)
					assert.NoError(t, err)
				}
			}
		}(g)
	}
	wg.Wait()
}
