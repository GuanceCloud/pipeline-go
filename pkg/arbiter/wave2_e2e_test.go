// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package arbiter_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/modeling"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/session"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestE2E_Wave2Primitives_PlatypusHeaderContractEvalUpdateAndDrift(t *testing.T) {
	script := `
# @arbiter-contract
# id: wave2_ueba_e2e
# version: 1
# state_epoch: 1
# execution:
#   profile: detect
#   trigger: event
#   interval: 1m
# state:
#   ttl: 30d
#   ttl_mode: sliding
# models:
#   svc_profile:
#     entity: service
#     strict_schema: true
#     features:
#       cpu_ema:
#         type: ema
#         half_life: 5m
#         direction: upper
#         min_samples: 5
#       client_ips:
#         type: hyperloglog
#         precision: 10
#         min_samples: 5
#       egress_mb:
#         type: contextual_numeric
#         max_contexts: 8
#         clamp_sigma: 4.0
#         direction: upper
#         min_samples: 5
#       latency_ms:
#         type: quantile
#         max_centroids: 64
#         direction: upper
#         min_samples: 5
#     gate:
#       max_anomaly_score: 0.70
#       cold_bypass: true
# drifts:
#   svc_pair_drift:
#     model: svc_profile
#     left: svc-alpha
#     right: svc-beta
#     features: [cpu_ema, client_ips, egress_mb, latency_ms]
#     min_samples: 5
# outputs:
#   signals:
#     wave2_anomaly:
#       cooldown: 10m
#       stage: 1
#       max_hops: 1
# @end-arbiter-contract

ctx = exec_context()
ev = ctx["input"]
mode = ev["mode"]

if mode == "train_or_attack" {
    res = model_eval_update("svc_profile", ev["obs"], ev["entity"])
    if res["gated"] {
        signal_emit("wave2_anomaly", "high", {
            "entity": ev["entity"],
            "score": res["score"],
            "learning": res["learning"],
            "cpu_score": res["features"]["cpu_ema"]["score"],
            "egress_score": res["features"]["egress_mb"]["score"],
            "latency_score": res["features"]["latency_ms"]["score"]
        })
    }
} elif mode == "readonly_eval" {
    res = model_eval("svc_profile", ev["obs"], ev["entity"])
    state_put("last_eval_score", res["score"])
    state_put("last_eval_egress", res["features"]["egress_mb"]["score"])
    state_put("last_eval_hll_card", res["features"]["client_ips"]["metrics"]["estimated_cardinality"])
    state_put("last_eval_p95", res["features"]["latency_ms"]["metrics"]["p95"])
} elif mode == "drift" {
    d = model_drift("svc_pair_drift")
    state_put("drift_status", d["drift_status"])
    state_put("drift_score", d["score"])
    state_put("drift_ema", d["features"]["cpu_ema"]["drift_score"])
    state_put("drift_hll", d["features"]["client_ips"]["drift_score"])
    state_put("drift_ctx", d["features"]["egress_mb"]["drift_score"])
    state_put("drift_q", d["features"]["latency_ms"]["drift_score"])
}
`

	compiled, c, err := arbiter.CompileWithContractHeader("wave2_e2e.p", script)
	require.NoError(t, err)
	require.NotNil(t, compiled)
	require.NotNil(t, c)

	for _, backend := range []string{"MemoryStore", "RedisStore"} {
		t.Run(backend, func(t *testing.T) {
			ctx := context.Background()
			clk := execctx.NewVirtualClock(time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC))

			var store state.StateStore
			if backend == "MemoryStore" {
				store = state.NewMemoryStore(state.WithClock(clk))
			} else {
				mockRedis := state.NewMockRedisClient(state.WithMockClock(clk))
				store = state.NewRedisStore(mockRedis, state.WithRedisClock(clk))
			}

			part := state.PartitionKey{
				WorkspaceUUID: "ws_wave2",
				RuleID:        c.ID,
				PartitionKey:  "__rule__",
				StateEpoch:    c.StateEpoch,
			}

			runStep := func(execID string, input map[string]any) (*session.DecisionSession, *session.CommitOutcome) {
				lease, err := store.AcquireLease(ctx, part, "worker-1", 30*time.Second, clk.Now().UnixMilli())
				require.NoError(t, err)
				defer func() { _ = store.ReleaseLease(ctx, lease) }()

				ec := &execctx.Context{
					WorkspaceUUID: part.WorkspaceUUID,
					RuleID:        c.ID,
					RuleVersion:   c.Version,
					StateEpoch:    c.StateEpoch,
					PartitionKey:  part.PartitionKey,
					ExecutionID:   execID,
					Profile:       execctx.ProfileDetect,
					EventTimeMS:   clk.Now().UnixMilli(),
					Clock:         clk,
					Input:         input,
				}
				sess, err := session.New(ec, c, store)
				require.NoError(t, err)

				err = compiled.Run(arbiter.WithSession(sess))
				require.NoError(t, err)

				out, err := sess.Commit(ctx, lease, clk.Now().UnixMilli(), "cur_"+execID, true)
				require.NoError(t, err)
				return sess, out
			}

			// 1. Train svc-alpha on 16 clean events (at 1m intervals matching contract interval: 1m,
			//    alternating single & batch inputs for HLL and Quantile, and corp (~50 MB) vs vpn (~500 MB) contexts).
			for i := 0; i < 16; i++ {
				clk.Advance(time.Minute)
				j := 2.0
				if i%2 == 0 {
					j = -2.0
				}
				var ipsObs any = fmt.Sprintf("10.1.0.%d", i%4)
				var latObs any = 20.0 + float64(i%5)
				if i%3 == 0 {
					ipsObs = []any{fmt.Sprintf("10.1.0.%d", i%4), fmt.Sprintf("10.1.1.%d", i)}
					latObs = []any{20.0 + float64(i%5), 22.0 + float64(i%4)}
				}
				ctxLabel := "corp"
				egressVal := 50.0 + j
				if i%2 == 1 {
					ctxLabel = "vpn"
					egressVal = 500.0 + 10.0*j
				}
				_, out := runStep(fmt.Sprintf("alpha_train_%d", i), map[string]any{
					"mode":   "train_or_attack",
					"entity": "svc-alpha",
					"obs": map[string]any{
						"cpu_ema":    30.0 + j,
						"client_ips": ipsObs,
						"egress_mb":  map[string]any{"context": ctxLabel, "value": egressVal},
						"latency_ms": latObs,
					},
				})
				assert.Empty(t, out.EmittedSignals, "clean training event %d must not trigger alert", i)
			}

			// 2. Read-only model_eval: 505 MB under vpn is NORMAL; verify HLL cardinality & Quantile P95 populated!
			clk.Advance(2 * time.Second)
			sessEval, _ := runStep("alpha_eval_ok", map[string]any{
				"mode":   "readonly_eval",
				"entity": "svc-alpha",
				"obs": map[string]any{
					"cpu_ema":    31.0,
					"client_ips": "10.1.0.1",
					"egress_mb":  map[string]any{"context": "vpn", "value": 505.0},
					"latency_ms": 23.0,
				},
			})
			recScore, err := sessEval.StateGet(ctx, "last_eval_score")
			require.NoError(t, err)
			evalScore, err := session.DecodeStateValue(recScore)
			require.NoError(t, err)
			assert.Less(t, evalScore.(float64), 0.30)

			recCard, err := sessEval.StateGet(ctx, "last_eval_hll_card")
			require.NoError(t, err)
			cardVal, err := session.DecodeStateValue(recCard)
			require.NoError(t, err)
			assert.GreaterOrEqual(t, cardVal.(int64), int64(8))

			recP95, err := sessEval.StateGet(ctx, "last_eval_p95")
			require.NoError(t, err)
			p95Val, err := session.DecodeStateValue(recP95)
			require.NoError(t, err)
			assert.InDelta(t, 24.0, p95Val.(float64), 3.0)

			// 3. Attack on svc-alpha: 500 MB under "corp" + CPU EMA spike + hidden outlier in quantile batch!
			//    UpdateGate MUST block baseline mutation and emit wave2_anomaly signal!
			clk.Advance(2 * time.Second)
			_, attackOut := runStep("alpha_attack", map[string]any{
				"mode":   "train_or_attack",
				"entity": "svc-alpha",
				"obs": map[string]any{
					"cpu_ema":    950.0,
					"client_ips": []any{"198.51.100.1", "198.51.100.2"},
					"egress_mb":  map[string]any{"context": "corp", "value": 500.0},
					"latency_ms": []any{21.0, 22.0, 9000.0},
				},
			})
			require.Len(t, attackOut.EmittedSignals, 1)
			sig := attackOut.EmittedSignals[0]
			assert.Equal(t, "wave2_anomaly", sig.SignalName)
			assert.Equal(t, "blocked", sig.Payload["learning"])
			assert.Greater(t, sig.Payload["score"].(float64), 0.90)
			assert.Greater(t, sig.Payload["cpu_score"].(float64), 0.90)
			assert.Greater(t, sig.Payload["egress_score"].(float64), 0.90)
			assert.Greater(t, sig.Payload["latency_score"].(float64), 0.85)

			// Verify attack did NOT poison svc-alpha's quantile P95!
			clk.Advance(2 * time.Second)
			sessPost, _ := runStep("alpha_eval_post_attack", map[string]any{
				"mode":   "readonly_eval",
				"entity": "svc-alpha",
				"obs": map[string]any{
					"cpu_ema":    31.0,
					"client_ips": "10.1.0.1",
					"egress_mb":  map[string]any{"context": "corp", "value": 51.0},
					"latency_ms": 22.0,
				},
			})
			recPostP95, err := sessPost.StateGet(ctx, "last_eval_p95")
			require.NoError(t, err)
			postP95, err := session.DecodeStateValue(recPostP95)
			require.NoError(t, err)
			assert.Less(t, postP95.(float64), 30.0, "gated attack must not poison quantile baseline")

			// 4. Train svc-beta on a dramatically shifted (stationary) distribution, then call model_drift("svc_pair_drift")!
			for i := 0; i < 12; i++ {
				clk.Advance(time.Minute)
				ips := make([]any, 0, 20)
				for k := 0; k < 20; k++ {
					ips = append(ips, fmt.Sprintf("203.0.113.%d_%d", i, k))
				}
				d := float64((3 - i%4) % 4)
				_, betaOut := runStep(fmt.Sprintf("beta_train_%d", i), map[string]any{
					"mode":   "train_or_attack",
					"entity": "svc-beta",
					"obs": map[string]any{
						"cpu_ema":    85.0 + float64(2-(i%3)),
						"client_ips": ips,
						"egress_mb":  map[string]any{"context": "corp", "value": 300.0 + d},
						"latency_ms": []any{250.0 + d, 280.0 + d},
					},
				})
				assert.Empty(t, betaOut.EmittedSignals, "svc-beta clean event %d must not be gated", i)
			}

			clk.Advance(2 * time.Second)
			sessDrift, _ := runStep("drift_eval", map[string]any{
				"mode": "drift",
			})
			readState := func(k string) any {
				rec, err := sessDrift.StateGet(ctx, k)
				require.NoError(t, err)
				v, err := session.DecodeStateValue(rec)
				require.NoError(t, err)
				return v
			}
			assert.Equal(t, "significant_drift", readState("drift_status"))
			assert.Greater(t, readState("drift_score").(float64), 0.75)
			assert.Greater(t, readState("drift_ema").(float64), 0.75)
			assert.Greater(t, readState("drift_hll").(float64), 0.80)
			assert.Greater(t, readState("drift_ctx").(float64), 0.75)
			assert.Greater(t, readState("drift_q").(float64), 0.75)
		})
	}
}

func TestSessionConvertObservations_Wave2Validation(t *testing.T) {
	spec := modeling.ModelSpec{
		Name:         "w2_conv",
		StrictSchema: true,
		Features: map[string]modeling.FeatureSpec{
			"e": {Type: modeling.PrimitiveEMA, HalfLifeSecs: modeling.Float64Ptr(120.0)},
			"h": {Type: modeling.PrimitiveHyperLogLog, Precision: modeling.Uint8Ptr(11)},
			"c": {Type: modeling.PrimitiveContextualNumeric, MaxContexts: modeling.IntPtr(8), ClampSigma: modeling.Float64Ptr(3.5)},
			"q": {Type: modeling.PrimitiveQuantile, MaxCentroids: modeling.IntPtr(32)},
		},
	}

	// Valid single + batch conversions.
	obs, ops, err := session.ConvertObservations(spec, map[string]any{
		"e": int64(42),
		"h": []any{"ip1", "ip2"},
		"c": map[string]any{"context": "vpn", "value": int64(100)},
		"q": []any{int64(10), 20.5},
	})
	require.NoError(t, err)
	assert.Equal(t, modeling.ObsNumeric, obs["e"].Kind)
	assert.Equal(t, 42.0, obs["e"].Value)
	assert.Equal(t, modeling.OpUpdateEMA, ops["e"].Kind)
	require.NotNil(t, ops["e"].HalfLifeSecs)
	assert.Equal(t, 120.0, *ops["e"].HalfLifeSecs)

	assert.Equal(t, modeling.ObsCategoryBatch, obs["h"].Kind)
	assert.Equal(t, []string{"ip1", "ip2"}, obs["h"].BatchItems)
	assert.Equal(t, modeling.OpObserveHLLBatch, ops["h"].Kind)
	require.NotNil(t, ops["h"].Precision)
	assert.Equal(t, uint8(11), *ops["h"].Precision)

	assert.Equal(t, modeling.ObsContextual, obs["c"].Kind)
	assert.Equal(t, "vpn", obs["c"].Context)
	assert.Equal(t, 100.0, obs["c"].Value)
	assert.Equal(t, modeling.OpObserveContextualNumeric, ops["c"].Kind)
	require.NotNil(t, ops["c"].MaxContexts)
	assert.Equal(t, 8, *ops["c"].MaxContexts)

	assert.Equal(t, modeling.ObsNumericBatch, obs["q"].Kind)
	assert.Equal(t, []float64{10.0, 20.5}, obs["q"].BatchValues)
	assert.Equal(t, modeling.OpObserveQuantileBatch, ops["q"].Kind)
	require.NotNil(t, ops["q"].MaxCentroids)
	assert.Equal(t, 32, *ops["q"].MaxCentroids)

	// Fail-closed invalid inputs.
	badInputs := []map[string]any{
		{"e": "not-a-number"},
		{"h": 123},
		{"h": []any{"ok", 99}},
		{"c": 42.0},
		{"c": map[string]any{"value": 10.0}},
		{"c": map[string]any{"context": "", "value": 10.0}},
		{"c": map[string]any{"context": "corp"}},
		{"c": map[string]any{"context": "corp", "value": "bad"}},
		{"q": "bad"},
		{"q": []any{1.0, "bad"}},
	}
	for idx, raw := range badInputs {
		_, _, err := session.ConvertObservations(spec, raw)
		assert.Error(t, err, "bad input #%d (%v) must fail closed", idx, raw)
	}
}
