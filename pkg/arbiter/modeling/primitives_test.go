package modeling

import (
	"encoding/json"
	"math"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMathConstantsAndEuclid(t *testing.T) {
	// MinPositiveF64 must match Rust f64::MIN_POSITIVE (normal 2^-1022), NOT subnormal 5e-324.
	assert.Equal(t, uint64(0x0010000000000000), math.Float64bits(MinPositiveF64))
	assert.True(t, IsNormal(MinPositiveF64))
	assert.False(t, IsNormal(math.SmallestNonzeroFloat64))
	assert.False(t, IsNormal(0.0))
	assert.False(t, IsNormal(math.NaN()))
	assert.False(t, IsNormal(math.Inf(1)))

	// Euclidean division / remainder for negative timestamps
	cases := []struct {
		a, b, q, r int64
	}{
		{7, 4, 1, 3},
		{-7, 4, -2, 1},
		{-1, 1000, -1, 999},
		{-1000, 1000, -1, 0},
		{-1001, 1000, -2, 999},
		{0, 60, 0, 0},
		{-3600, 3600, -1, 0},
		{-1, 24, -1, 23},
	}
	for _, tc := range cases {
		q := DivEuclid(tc.a, tc.b)
		r := RemEuclid(tc.a, tc.b)
		assert.Equal(t, tc.q, q, "DivEuclid(%d, %d)", tc.a, tc.b)
		assert.Equal(t, tc.r, r, "RemEuclid(%d, %d)", tc.a, tc.b)
		assert.Equal(t, tc.a, q*tc.b+r)
	}
}

func TestCompensatedSumCompressionAndMidpoint(t *testing.T) {
	var cs CompensatedSum
	for i := 0; i < 120; i++ {
		mag := math.Pow(10, float64((i%15)+1))
		cs.Add(mag)
		cs.Add(1.0)
		cs.Add(-mag)
	}
	assert.LessOrEqual(t, len(cs.Terms()), 40, "CompensatedSum must auto-compress <= 40 terms")
	assert.InDelta(t, 120.0, cs.Value(), 1e-9)

	// Priest midpoint rounding check (both signs)
	for _, sign := range []float64{1.0, -1.0} {
		w, err := NewRollingWindowState(1, 1)
		require.NoError(t, err)
		require.NoError(t, w.Observe(sign, 0))
		require.NoError(t, w.Observe(sign*(Float64Epsilon/2.0), 0))
		assert.Equal(t, sign, w.WindowSum)
		require.NoError(t, w.Observe(sign*math.Float64frombits(1), 0))
		assert.Equal(t, sign*(1.0+Float64Epsilon), w.WindowSum)
		assert.True(t, w.Buckets[0].ValidSumTerms())
	}
}

func TestPRIM01_04_NumericAndPeriodicSubnormalSmallWeightsAndResiduals(t *testing.T) {
	// PRIM-01: Subnormal M2 dispersion recovery
	m2 := math.Float64frombits(1)
	expectedStd := math.Sqrt(m2) / math.Sqrt(15.0)
	legacyStd := math.Sqrt(m2 / 15.0)
	assert.Equal(t, 0.0, legacyStd)

	num := &NumericStatsState{}
	require.NoError(t, num.ObserveBatch(16, 0.0, m2, -1e-162, 1e-162, 0.0, 0))
	num.StdDev = legacyStd
	ev, err := num.EvaluateValue("num", -expectedStd, nil, DirectionBoth)
	require.NoError(t, err)
	assert.Equal(t, expectedStd, ev.Metrics["std_dev"])
	assert.Equal(t, -1.0, ev.Metrics["z_score"])

	cp, err := NewChangePointState(0.5, 5.0, false)
	require.NoError(t, err)
	cp.Count = 16
	cp.M2 = m2
	cp.StdDev = legacyStd
	cpEv, err := cp.EvaluateValue("cp", -expectedStd, nil, DirectionBoth)
	require.NoError(t, err)
	assert.Equal(t, expectedStd, cpEv.Metrics["std_dev"])
	assert.Equal(t, -1.0, cpEv.Metrics["z_score"])

	// PRIM-02/03: Small weights survive 60 half-lives and large batch merges
	large := math.Exp2(60)
	for _, events := range [][2][2]float64{
		{{large, 0}, {0.0, 60000}},
		{{0.0, 60000}, {large, 0}},
	} {
		n := &NumericStatsState{}
		p, err := NewPeriodicProfileState(CycleHourly24, 0)
		require.NoError(t, err)
		for _, e := range events {
			require.NoError(t, n.ObserveWithOptions(e[0], int64(e[1]), nil, Float64Ptr(1.0)))
			require.NoError(t, p.ObserveWithDecay(e[0], int64(e[1]), Float64Ptr(1.0)))
		}
		assert.Equal(t, 1.0, n.Mean)
		assert.Equal(t, 1.0, p.Slots[0].Mean)
	}
	batch := &NumericStatsState{}
	require.NoError(t, batch.Observe(large, 0))
	require.NoError(t, batch.ObserveBatch(1<<60, 0.0, 0.0, 0.0, 0.0, 0.0, 1))
	assert.Equal(t, 1.0, batch.Mean)

	// PRIM-04: Repeated late events preserve Kish dispersion across reload and merge
	build := func(evs [][2]float64) (*NumericStatsState, *PeriodicProfileState) {
		n := &NumericStatsState{}
		p, err := NewPeriodicProfileState(CycleHourly24, 0)
		require.NoError(t, err)
		for _, e := range evs {
			require.NoError(t, n.ObserveWithOptions(e[0], int64(e[1]), nil, Float64Ptr(1.0)))
			require.NoError(t, p.ObserveWithDecay(e[0], int64(e[1]), Float64Ptr(1.0)))
		}
		return n, p
	}
	lateN, lateP := build([][2]float64{{1.0, 0}})
	for _, first := range []float64{0.0, 1.0} {
		expected := math.Sqrt((first*first + 1.0) / 4.0)
		pairN, pairP := build([][2]float64{{0.0, 60000}, {first, 0}})
		if first != 0.0 {
			pairN.WeightCorrection = 0.0
			pairP.Slots[0].WeightCorrection = 0.0
		}
		rawN, err := EncodeFeature(pairN)
		require.NoError(t, err)
		decN, err := DecodeFeature(PrimitiveNumericStats, rawN)
		require.NoError(t, err)
		nReloaded := decN.(*NumericStatsState)

		rawP, err := EncodeFeature(pairP)
		require.NoError(t, err)
		decP, err := DecodeFeature(PrimitivePeriodicProfile, rawP)
		require.NoError(t, err)
		pReloaded := decP.(*PeriodicProfileState)

		obsN := nReloaded.Clone().(*NumericStatsState)
		require.NoError(t, obsN.Observe(1.0, 0))
		assert.InDelta(t, expected, obsN.StdDev, 1e-14)

		obsP := pReloaded.Clone().(*PeriodicProfileState)
		require.NoError(t, obsP.Observe(1.0, 0))
		assert.InDelta(t, expected, obsP.Slots[0].StdDev(), 1e-14)

		m1 := nReloaded.Clone().(*NumericStatsState)
		require.NoError(t, m1.MergeNumeric(lateN))
		assert.InDelta(t, expected, m1.StdDev, 1e-14)

		m2 := lateN.Clone().(*NumericStatsState)
		require.NoError(t, m2.MergeNumeric(nReloaded))
		assert.InDelta(t, expected, m2.StdDev, 1e-14)

		pm1 := pReloaded.Clone().(*PeriodicProfileState)
		require.NoError(t, pm1.MergePeriodic(lateP))
		assert.InDelta(t, expected, pm1.Slots[0].StdDev(), 1e-14)

		pm2 := lateP.Clone().(*PeriodicProfileState)
		require.NoError(t, pm2.MergePeriodic(pReloaded))
		assert.InDelta(t, expected, pm2.Slots[0].StdDev(), 1e-14)
	}
}

func TestNumericStatsWelfordWinsorizationAndBatch(t *testing.T) {
	data := []float64{10, 12, 14, 11, 13, 50, 52, 48}
	single := &NumericStatsState{}
	for i, v := range data {
		require.NoError(t, single.Observe(v, int64(i)*1000))
	}
	first := &NumericStatsState{}
	for i, v := range data[:5] {
		require.NoError(t, first.Observe(v, int64(i)*1000))
	}
	second := &NumericStatsState{}
	for i, v := range data[5:] {
		require.NoError(t, second.Observe(v, int64(i+5)*1000))
	}
	require.NoError(t, first.ObserveBatch(second.Count, second.Mean, second.M2, second.Min, second.Max, second.LastValue, 7000))
	assert.Equal(t, single.Count, first.Count)
	assert.InDelta(t, single.Mean, first.Mean, 1e-10)
	assert.InDelta(t, single.M2, first.M2, 1e-10)
	assert.InDelta(t, single.StdDev, first.StdDev, 1e-10)
	assert.Equal(t, single.Min, first.Min)
	assert.Equal(t, single.Max, first.Max)

	// Winsorization clamp_sigma
	stats := &NumericStatsState{}
	for i := 0; i < 20; i++ {
		require.NoError(t, stats.ObserveWithClamp(100.0+float64(i%5), int64(i)*1000, Float64Ptr(4.0)))
	}
	stdBefore := stats.StdDev
	require.NoError(t, stats.ObserveWithClamp(100000.0, 21000, Float64Ptr(4.0)))
	assert.Equal(t, uint64(1), stats.ClampedCount)
	assert.Equal(t, 100000.0, stats.LastValue)
	assert.Less(t, stats.StdDev, stdBefore*2.0)

	// Reject NaN/Inf
	assert.Error(t, stats.Observe(math.NaN(), 22000))
	assert.Error(t, stats.Observe(math.Inf(1), 22000))
}

func TestChangePointCUSUMAndPRIM15Agreement(t *testing.T) {
	cp, err := NewChangePointState(0.5, 3.5, false)
	require.NoError(t, err)
	for ts := int64(0); ts < 5; ts++ {
		_, err := cp.Observe(10.0, ts, nil, nil, nil)
		require.NoError(t, err)
	}
	preview, err := cp.EvaluateValue("shift", 20.0, nil, DirectionBoth)
	require.NoError(t, err)
	assert.Equal(t, 3.5, preview.Metrics["projected_cusum_max"])
	trig, err := cp.Observe(20.0, 5, nil, nil, nil)
	require.NoError(t, err)
	assert.True(t, trig)
	assert.Equal(t, 3.5, cp.CusumPos)

	preview2, err := cp.EvaluateValue("shift", 100.0, nil, DirectionBoth)
	require.NoError(t, err)
	trig2, err := cp.Observe(100.0, 6, nil, nil, nil)
	require.NoError(t, err)
	assert.False(t, trig2)
	assert.Equal(t, preview2.Metrics["projected_cusum_max"], cp.CusumPos)

	preview3, err := cp.EvaluateValue("shift", 1000.0, nil, DirectionBoth)
	require.NoError(t, err)
	trig3, err := cp.Observe(1000.0, 7, nil, nil, nil)
	require.NoError(t, err)
	assert.False(t, trig3)
	assert.Equal(t, preview3.Metrics["projected_cusum_max"], cp.CusumPos)
	assert.Equal(t, uint64(1), cp.ChangePointsDetected)

	// Sustained low-grade shift detection
	cp2, err := NewChangePointState(0.5, 5.0, false)
	require.NoError(t, err)
	offsets := [4]float64{-2.0, 2.0, -1.5, 1.5}
	for i := 0; i < 30; i++ {
		tr, err := cp2.Observe(100.0+offsets[i%4], int64(i)*1000, nil, nil, nil)
		require.NoError(t, err)
		assert.False(t, tr)
	}
	detected := false
	for step := 0; step < 10; step++ {
		tr, err := cp2.Observe(103.5, int64(30+step)*1000, nil, nil, nil)
		require.NoError(t, err)
		if tr {
			detected = true
		}
	}
	assert.True(t, detected)
	ev, err := cp2.EvaluateValue("slow_exfil", 103.5, nil, DirectionBoth)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, ev.Score, 0.80)
}

func TestRollingWindowCancellationAndRollover(t *testing.T) {
	large := math.Exp2(300)
	middle := math.Exp2(150)
	values := []float64{large, middle, 1.0, -large, -middle}
	for _, timestamps := range [][]int64{{0, 0, 0, 0, 0}, {-2000, 0, 1000, 3000, 2000}} {
		direct, err := NewRollingWindowState(1, 6)
		require.NoError(t, err)
		left, err := NewRollingWindowState(1, 6)
		require.NoError(t, err)
		right, err := NewRollingWindowState(1, 6)
		require.NoError(t, err)
		for i, v := range values {
			require.NoError(t, direct.Observe(v, timestamps[i]))
			if i < 3 {
				require.NoError(t, left.Observe(v, timestamps[i]))
			} else {
				require.NoError(t, right.Observe(v, timestamps[i]))
			}
		}
		encoded, err := EncodeFeature(left)
		require.NoError(t, err)
		dec, err := DecodeFeature(PrimitiveRollingWindow, encoded)
		require.NoError(t, err)
		left = dec.(*RollingWindowState)
		require.NoError(t, left.MergeWindow(right))
		for _, st := range []*RollingWindowState{direct, left} {
			assert.Equal(t, 1.0, st.WindowSum)
			_, sum3, _ := st.ActiveTotals(3000)
			assert.Equal(t, 1.0, sum3)
			c9, s9, b9 := st.ActiveTotals(9000)
			assert.Equal(t, uint64(0), c9)
			assert.Equal(t, 0.0, s9)
			assert.Equal(t, 0, b9)
		}
	}
}

func TestRollingDistinctPromotionProjectionAndPeerRollup(t *testing.T) {
	// Projected cardinality matches next write at exact_threshold boundary
	for p := uint8(6); p <= 10; p++ {
		st, err := NewRollingDistinctState(60, 3, 32, p, nil)
		require.NoError(t, err)
		for i := 0; i < 32; i++ {
			require.NoError(t, st.Observe("u"+itoa(i), 0))
		}
		for _, probe := range []struct {
			item string
			ts   int64
		}{{"u0", 0}, {"u33", 0}, {"u33", 60000}} {
			preview, err := st.EvaluateItem("users", probe.item, probe.ts, nil, DirectionUpper)
			require.NoError(t, err)
			projected, err := st.ProjectItemBucketDistinct(probe.item, probe.ts)
			require.NoError(t, err)
			next := st.Clone().(*RollingDistinctState)
			require.NoError(t, next.Observe(probe.item, probe.ts))
			assert.Equal(t, next.CurrentBucketDistinct, projected)
			assert.Equal(t, next.CurrentBucketDistinct, preview.Metrics["projected_bucket_distinct"])
			assert.Equal(t, next.WindowDistinct, preview.Metrics["projected_window_distinct"])
		}
	}

	// Peer rollup distribution & tainted bucket exclusion
	t0 := int64(1_700_000_000_000)
	peer, err := NewRollingDistinctState(300, 4, 16, 8, Float64Ptr(4.0))
	require.NoError(t, err)
	for d := 0; d < 20; d++ {
		dev, err := NewRollingDistinctState(300, 4, 16, 8, Float64Ptr(4.0))
		require.NoError(t, err)
		for b := int64(0); b < 4; b++ {
			require.NoError(t, dev.Observe("buyer:"+itoa(d), t0+b*300000))
		}
		require.NoError(t, peer.MergeForPeerRollup(dev))
	}
	assert.Empty(t, peer.Buckets)
	assert.Equal(t, uint64(80), peer.History.ClosedBuckets)
	assert.InDelta(t, 1.0, peer.BucketMean, 1e-9)
	assert.Equal(t, uint64(1), peer.History.Max)

	evBad, err := peer.EvaluateCount("distinct_buyers_5m", 5.0, t0, Uint64Ptr(8), DirectionUpper)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, evBad.Score, 0.85)
}

func TestPeriodicProfileOffHoursAndWeekdayWeekend48(t *testing.T) {
	// 1970-01-01 = Thu (weekday), 1970-01-03 05:00 UTC = Sat (weekend slot 24+5=29)
	assert.Equal(t, 5, CycleWeekdayWeekend48.SlotIndex(5*3600*1000, 0))
	assert.Equal(t, 29, CycleWeekdayWeekend48.SlotIndex((2*86400+5*3600)*1000, 0))
	// Negative timestamp before 1970-01-01: 1969-12-31 23:00 UTC (Wednesday hour 23)
	assert.Equal(t, 23, CycleHourly24.SlotIndex(-3600*1000, 0))
	assert.Equal(t, 2*24+23, CycleWeekly168.SlotIndex(-3600*1000, 0)) // Wed=2, hour=23

	p1, err := NewPeriodicProfileState(CycleHourly24, 0)
	require.NoError(t, err)
	p2, err := NewPeriodicProfileState(CycleHourly24, 0)
	require.NoError(t, err)
	for day := int64(0); day < 5; day++ {
		for hour := int64(9); hour < 17; hour++ {
			ts := (day*86400 + hour*3600) * 1000
			v := 10.0 + float64(hour%3)
			if day < 3 {
				require.NoError(t, p1.Observe(v, ts))
			} else {
				require.NoError(t, p2.Observe(v, ts))
			}
		}
	}
	require.NoError(t, p1.MergePeriodic(p2))
	assert.Equal(t, uint64(40), p1.TotalCount)

	dayEval, err := p1.EvaluateValue("login_hours", 11.0, 10*3600*1000, nil, DirectionBoth)
	require.NoError(t, err)
	assert.Less(t, dayEval.Score, 0.25)

	nightEval, err := p1.EvaluateValue("login_hours", 10.0, 3*3600*1000, nil, DirectionBoth)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, nightEval.Score, 0.80)
	assert.Equal(t, "high", nightEval.Severity)
}

func TestCategoryFreqSubkeyTTLGhostCountFixPRIM07(t *testing.T) {
	// PRIM-07: capacity-evicted ghost counts must clear to 0 once latest_ts ages past subkey_ttl_secs
	cat, err := NewCategoryFreqState(2, Uint64Ptr(10), nil)
	require.NoError(t, err)
	require.NoError(t, cat.Observe("a", 10, nil, nil, nil, 1000))
	require.NoError(t, cat.Observe("b", 10, nil, nil, nil, 2000))
	require.NoError(t, cat.Observe("c", 10, nil, nil, nil, 3000)) // evicts "a", ghost count 10 remains in TotalCount
	assert.Equal(t, uint64(30), cat.TotalCount)
	assert.Equal(t, uint64(30), cat.EffectiveTotalAt(5000))
	// After 20s (> 10s TTL from latest=3s), even ghost counts must expire -> EffectiveTotalAt == 0!
	assert.Equal(t, uint64(0), cat.EffectiveTotalAt(20000))
	assert.False(t, cat.IsScorable(20000))

	ev := cat.EvaluateKey("ip", "new_ip", 20000, nil)
	assert.Equal(t, uint64(0), ev.EffectiveSamples)
	assert.Equal(t, MaturityCold, ev.Maturity)
}

func TestRateStatsSmallSampleProtectionAndDecayMerge(t *testing.T) {
	st, err := NewRateStatsState(Float64Ptr(1.0), Float64Ptr(1.0), nil)
	require.NoError(t, err)
	require.NoError(t, st.Observe(50, 1000, 1_700_000_000_000, nil, nil, nil))

	// 1/1 failure should stay protected (< 0.50)
	tiny, err := st.EvaluateCounts("fail_rate", 1, 1, Uint64Ptr(20), DirectionUpper)
	require.NoError(t, err)
	assert.Less(t, tiny.Score, 0.50)

	// 10/10 failures must score critical (> 0.95)
	burst, err := st.EvaluateCounts("fail_rate", 10, 10, Uint64Ptr(20), DirectionUpper)
	require.NoError(t, err)
	assert.Greater(t, burst.Score, 0.95)

	// 0/50 under Upper -> normal
	zeroUp, err := st.EvaluateCounts("fail_rate", 0, 50, Uint64Ptr(20), DirectionUpper)
	require.NoError(t, err)
	assert.Less(t, zeroUp.Score, 0.05)

	// 0/200 under Lower -> drop detected
	zeroLo, err := st.EvaluateCounts("fail_rate", 0, 200, Uint64Ptr(20), DirectionLower)
	require.NoError(t, err)
	assert.Greater(t, zeroLo.Score, 0.70)

	// Decay adaptation and merge
	a, err := NewRateStatsState(Float64Ptr(1.0), Float64Ptr(1.0), Float64Ptr(3600.0))
	require.NoError(t, err)
	t0 := int64(1_700_000_000_000)
	require.NoError(t, a.Observe(80, 100, t0, nil, nil, nil))
	require.NoError(t, a.Observe(2, 100, t0+12*3_600_000, nil, nil, nil))
	assert.Less(t, a.PosteriorMean, 0.05)
}

func TestConcurrentReadEvaluationAndJSONMarshalingRaceFree(t *testing.T) {
	spec := ModelSpec{
		Name:        "concurrent_model",
		Aggregation: AggSoftMax,
		Features: map[string]FeatureSpec{
			"num":  {Type: PrimitiveNumericStats},
			"rate": {Type: PrimitiveRateStats},
			"cp":   {Type: PrimitiveChangePoint},
			"win":  {Type: PrimitiveRollingWindow},
			"rd":   {Type: PrimitiveRollingDistinct},
			"per":  {Type: PrimitivePeriodicProfile, DecayHalfLifeSecs: Float64Ptr(3600)},
			"cat":  {Type: PrimitiveCategoryFreq, DecayHalfLifeSecs: Float64Ptr(3600)},
		},
	}
	eng := NewEngine()
	var ent *EntityState
	for i := 0; i < 25; i++ {
		ts := int64(1_700_000_000_000 + i*60000)
		ops := map[string]FeatureOp{
			"num":  ObserveNumericOp(10.0 + float64(i%3)),
			"rate": ObserveRateOp(1, 20),
			"cp":   ObserveChangePointOp(10.0 + float64(i%2)),
			"win":  ObserveWindowOp(5.0),
			"rd":   ObserveRollingDistinctOp("item_" + itoa(i%10)),
			"per":  ObservePeriodicOp(10.0 + float64(i%3)),
			"cat":  ObserveCategoryOp("k_"+itoa(i%20), 1),
		}
		var err error
		ent, _, err = eng.EvalAndUpdate(spec, ent, EvalUpdateRequest{
			EntityKey: "u1",
			Ops:       ops,
			EventTSMS: ts,
		}, nil)
		require.NoError(t, err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for iter := 0; iter < 20; iter++ {
				ev, err := eng.Evaluate(spec, ent, EvalRequest{
					EntityKey: "u1",
					EventTSMS: 1_700_000_000_000 + int64(26+iter)*60000,
					Observations: map[string]Observation{
						"num":  NumericObs(12.0),
						"rate": RateObs(2, 20),
						"cp":   NumericObs(11.0),
						"win":  NumericObs(5.0),
						"rd":   CategoryObs("item_" + itoa(id)),
						"per":  NumericObs(11.0),
						"cat":  CategoryObs("k_0"),
					},
				}, nil)
				assert.NoError(t, err)
				assert.True(t, IsFinite(ev.Score))

				// Concurrent JSON marshal on lazy-decay states must be race-free
				_, err = json.Marshal(ent.Features["per"])
				assert.NoError(t, err)
				_, err = json.Marshal(ent.Features["cat"])
				assert.NoError(t, err)
			}
		}(g)
	}
	wg.Wait()
}

func TestComputePeerRollupDeterministicNMaxCap(t *testing.T) {
	spec := ModelSpec{
		Name: "cap_model",
		Features: map[string]FeatureSpec{
			"x": {Type: PrimitiveNumericStats},
		},
	}
	eng := NewEngine()
	const total = DefaultRollupMaxMembers + 15 // 4015 > 4000
	membersAsc := make([]*EntityState, total)
	membersDesc := make([]*EntityState, total)
	for i := 0; i < total; i++ {
		e := NewEntityState("e_" + padInt(i, 5))
		s := &NumericStatsState{}
		require.NoError(t, s.Observe(float64(i), 1000))
		e.Features["x"] = s
		e.SyncMeta(spec)
		membersAsc[i] = e
		membersDesc[total-1-i] = e
	}
	rAsc, repAsc, err := eng.ComputePeerRollup(spec, "group:all", membersAsc, nil)
	require.NoError(t, err)
	rDesc, repDesc, err := eng.ComputePeerRollup(spec, "group:all", membersDesc, nil)
	require.NoError(t, err)

	assert.Equal(t, total, repAsc.EligibleMembers)
	assert.Equal(t, DefaultRollupMaxMembers, repAsc.IncludedMembers)
	assert.True(t, repAsc.Capped)
	assert.Equal(t, repAsc.IncludedMembers, repDesc.IncludedMembers)
	assert.Equal(t, rAsc.Features["x"].(*NumericStatsState).Count, uint64(DefaultRollupMaxMembers))
	assert.InDelta(t, rAsc.Features["x"].(*NumericStatsState).Mean, rDesc.Features["x"].(*NumericStatsState).Mean, 1e-12)
	assert.InDelta(t, rAsc.Features["x"].(*NumericStatsState).M2, rDesc.Features["x"].(*NumericStatsState).M2, 1e-9)
}

func padInt(n, width int) string {
	s := itoa(n)
	for len(s) < width {
		s = "0" + s
	}
	return s
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := false
	if n < 0 {
		neg = true
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
