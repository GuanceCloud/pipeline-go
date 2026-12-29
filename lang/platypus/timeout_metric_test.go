// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package platypus

import (
	"testing"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/lang"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/pipeline-go/stats"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func collectMetricTotal(t *testing.T, st *stats.RecStats, wantName string) (float64, int) {
	t.Helper()
	reg := prometheus.NewRegistry()
	for _, c := range st.Metrics() {
		require.NoError(t, reg.Register(c))
	}
	fams, err := reg.Gather()
	require.NoError(t, err)
	for _, fam := range fams {
		if fam.GetName() == wantName {
			var sum float64
			for _, m := range fam.GetMetric() {
				if m.GetCounter() != nil {
					sum += m.GetCounter().GetValue()
				} else if m.GetUntyped() != nil {
					sum += m.GetUntyped().GetValue()
				}
			}
			return sum, len(fam.GetMetric())
		}
	}
	return 0, 0
}

type countingTimeoutSignal struct {
	triggerAt int
	calls     int
}

func (s *countingTimeoutSignal) ExitSignal() bool {
	s.calls++
	return s.calls >= s.triggerAt
}

func TestTimeoutMetricVMAndLegacyAndBatch(t *testing.T) {
	st := stats.NewRecStats("test", "pipeline", nil, 16)
	stats.SetStats(st)
	defer stats.SetStats(nil)

	const src = `
i = 0
for ; i < 10000; i = i + 1 {
	pt_kvs_set("step", i)
}
`
	scs, errs := NewScripts(map[string]string{"loop.p": src}, lang.WithCat(point.Logging))
	require.Empty(t, errs)
	sc := scs["loop.p"]

	// 1. Normal completion emits 0 timeout series (no cardinality bloat).
	ptOK := point.NewPoint("svc", point.KVs{}.Add("message", "ok"), point.DefaultLoggingOptions()...)
	require.NoError(t, sc.Run(ptinput.PtWrap(point.Logging, ptOK), nil, nil))
	toVal, toSeries := collectMetricTotal(t, st, "test_pipeline_timeout_point_total")
	assert.Equal(t, float64(0), toVal)
	assert.Equal(t, 0, toSeries)

	// 2. VM single-point signal exit returns nil, keeps error=0, increments timeout_point_total by 1.
	sigVM := &countingTimeoutSignal{triggerAt: 2}
	ptTO := point.NewPoint("svc", point.KVs{}.Add("message", "to"), point.DefaultLoggingOptions()...)
	require.NoError(t, sc.Run(ptinput.PtWrap(point.Logging, ptTO), sigVM, nil))
	toVal, toSeries = collectMetricTotal(t, st, "test_pipeline_timeout_point_total")
	errVal, _ := collectMetricTotal(t, st, "test_pipeline_error_point_total")
	assert.Equal(t, float64(1), toVal)
	assert.Equal(t, 1, toSeries)
	assert.Equal(t, float64(0), errVal)

	// 3. VM RunBatch signal exit increments timeout_point_total.
	sigBatch := &countingTimeoutSignal{triggerAt: 2}
	pts := []*point.Point{
		point.NewPoint("svc", point.KVs{}.Add("message", "b1"), point.DefaultLoggingOptions()...),
		point.NewPoint("svc", point.KVs{}.Add("message", "b2"), point.DefaultLoggingOptions()...),
	}
	res := sc.RunBatch(pts, sigBatch, nil)
	assert.True(t, res.Interrupted)
	toVal, _ = collectMetricTotal(t, st, "test_pipeline_timeout_point_total")
	assert.Equal(t, float64(3), toVal)

	// 4. Legacy AST signal exit also increments timeout_point_total.
	scsLeg, errsLeg := NewScripts(map[string]string{"loop_leg.p": src},
		lang.WithCat(point.Logging),
		lang.WithBackend(lang.BackendLegacy),
	)
	require.Empty(t, errsLeg)
	sigLeg := &countingTimeoutSignal{triggerAt: 2}
	ptLeg := point.NewPoint("svc", point.KVs{}.Add("message", "leg"), point.DefaultLoggingOptions()...)
	require.NoError(t, scsLeg["loop_leg.p"].Run(ptinput.PtWrap(point.Logging, ptLeg), sigLeg, nil))
	toVal, _ = collectMetricTotal(t, st, "test_pipeline_timeout_point_total")
	assert.Equal(t, float64(4), toVal)

	// Keep dto import used cleanly if needed in future assertions.
	_ = dto.Metric{}
}
