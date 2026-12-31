// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package contract

import (
	"testing"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWave2ContractYAMLJSONAndHeaderValidation(t *testing.T) {
	script := `
# @arbiter-contract
# id: wave2_primitives_rule
# version: 1
# state_epoch: 1
# execution:
#   profile: detect
#   interval: 5m
# state:
#   ttl: 30d
#   ttl_mode: sliding
# models:
#   wave2_model:
#     entity: user_id
#     strict_schema: true
#     features:
#       latency_ema:
#         type: ema
#         half_life: 10m
#         direction: upper
#         min_samples: 5
#       unique_ips:
#         type: hyperloglog
#         precision: 12
#         min_samples: 5
#       bytes_by_net:
#         type: contextual_numeric
#         max_contexts: 16
#         clamp_sigma: 4.0
#         half_life: 7d
#         direction: upper
#         min_samples: 10
#       resp_ms:
#         type: quantile
#         max_centroids: 128
#         direction: upper
#         min_samples: 10
#     gate:
#       max_anomaly_score: 0.75
#       cold_bypass: true
# drifts:
#   wave2_drift:
#     model: wave2_model
#     left: current_entity
#     right: peer:global
#     features: [latency_ema, unique_ips, bytes_by_net, resp_ms]
#     min_samples: 5
# @end-arbiter-contract

res = model_eval_update("wave2_model", {
    "latency_ema": 42.5,
    "unique_ips": ["10.0.0.1", "10.0.0.2"],
    "bytes_by_net": {"context": "corp", "value": 120.0},
    "resp_ms": [12.0, 15.0, 18.0]
})
d = model_drift("wave2_drift")
`

	allowed := map[string]*runtimev2.Fn{
		"model_eval_update": headerStubFn("model_eval_update"),
		"model_drift":       headerStubFn("model_drift"),
	}
	c, report, err := CheckScriptWithHeader(script, allowed)
	require.NoError(t, err)
	require.NotNil(t, c)
	require.True(t, report.Valid, "expected valid Wave-2 contract header, got issues: %+v", report.Issues)

	feats := c.Models["wave2_model"].Features
	assert.Equal(t, "ema", feats["latency_ema"].Type)
	assert.Equal(t, "10m", feats["latency_ema"].HalfLife)
	assert.Equal(t, uint8(12), feats["unique_ips"].Precision)
	require.NotNil(t, feats["bytes_by_net"].MaxContexts)
	assert.Equal(t, 16, *feats["bytes_by_net"].MaxContexts)
	assert.Equal(t, 4.0, feats["bytes_by_net"].ClampSigma)
	require.NotNil(t, feats["resp_ms"].MaxCentroids)
	assert.Equal(t, 128, *feats["resp_ms"].MaxCentroids)

	// JSON parsing with numeric half_life_secs and decay_half_life_secs.
	jsonData := `{
  "id": "wave2_json",
  "execution": {"profile": "detect"},
  "models": {
    "m": {
      "entity": "svc",
      "features": {
        "e": {"type": "ema", "half_life_secs": 300},
        "h": {"type": "hyperloglog", "p": 14},
        "c": {"type": "contextual_numeric", "max_contexts": 32, "clamp_sigma": 3.5, "decay_half_life_secs": 86400},
        "q": {"type": "quantile", "max_centroids": 256, "direction": "both"}
      }
    }
  }
}`
	jc, err := ParseJSON([]byte(jsonData))
	require.NoError(t, err)
	jrep := ValidateContract(jc)
	require.True(t, jrep.Valid, "expected valid Wave-2 JSON contract, got issues: %+v", jrep.Issues)
}

func TestWave2ContractFailClosedValidation(t *testing.T) {
	cases := []struct {
		name     string
		feat     FeatureSpec
		wantCode string
	}{
		{
			name:     "unknown_primitive_type",
			feat:     FeatureSpec{Type: "unknown_sketch"},
			wantCode: "INVALID_FEATURE_TYPE",
		},
		{
			name:     "hll_precision_too_low",
			feat:     FeatureSpec{Type: "hyperloglog", Precision: 7},
			wantCode: "MODEL_HLL_PRECISION_INVALID",
		},
		{
			name:     "hll_precision_too_high",
			feat:     FeatureSpec{Type: "hyperloglog", Precision: 15},
			wantCode: "MODEL_HLL_PRECISION_INVALID",
		},
		{
			name:     "hll_direction_not_supported",
			feat:     FeatureSpec{Type: "hyperloglog", Precision: 10, Direction: "upper"},
			wantCode: "INVALID_FEATURE_DIRECTION",
		},
		{
			name:     "contextual_max_contexts_zero",
			feat:     FeatureSpec{Type: "contextual_numeric", MaxContexts: IntPtr(0)},
			wantCode: "MODEL_CONTEXTUAL_MAX_CONTEXTS_INVALID",
		},
		{
			name:     "contextual_max_contexts_one",
			feat:     FeatureSpec{Type: "contextual_numeric", MaxContexts: IntPtr(1)},
			wantCode: "MODEL_CONTEXTUAL_MAX_CONTEXTS_INVALID",
		},
		{
			name:     "contextual_max_contexts_too_high",
			feat:     FeatureSpec{Type: "contextual_numeric", MaxContexts: IntPtr(65)},
			wantCode: "MODEL_CONTEXTUAL_MAX_CONTEXTS_INVALID",
		},
		{
			name:     "contextual_clamp_sigma_below_one",
			feat:     FeatureSpec{Type: "contextual_numeric", ClampSigma: 0.5},
			wantCode: "INVALID_FEATURE_CLAMP_SIGMA",
		},
		{
			name:     "contextual_clamp_sigma_negative",
			feat:     FeatureSpec{Type: "contextual_numeric", ClampSigma: -2.0},
			wantCode: "INVALID_FEATURE_CLAMP_SIGMA",
		},
		{
			name:     "quantile_max_centroids_zero",
			feat:     FeatureSpec{Type: "quantile", MaxCentroids: IntPtr(0)},
			wantCode: "MODEL_QUANTILE_MAX_CENTROIDS_INVALID",
		},
		{
			name:     "quantile_max_centroids_too_low",
			feat:     FeatureSpec{Type: "quantile", MaxCentroids: IntPtr(7)},
			wantCode: "MODEL_QUANTILE_MAX_CENTROIDS_INVALID",
		},
		{
			name:     "quantile_max_centroids_too_high",
			feat:     FeatureSpec{Type: "quantile", MaxCentroids: IntPtr(513)},
			wantCode: "MODEL_QUANTILE_MAX_CENTROIDS_INVALID",
		},
		{
			name:     "ema_half_life_secs_zero",
			feat:     FeatureSpec{Type: "ema", HalfLifeSecs: Float64Ptr(0)},
			wantCode: "INVALID_FEATURE_HALFLIFE",
		},
		{
			name:     "ema_half_life_secs_negative",
			feat:     FeatureSpec{Type: "ema", HalfLifeSecs: Float64Ptr(-10)},
			wantCode: "INVALID_FEATURE_HALFLIFE",
		},
		{
			name:     "ema_conflicting_half_life_aliases",
			feat:     FeatureSpec{Type: "ema", HalfLife: "5m", HalfLifeSecs: Float64Ptr(60)},
			wantCode: "MODEL_FEATURE_ALIAS_CONFLICT",
		},
		{
			name:     "window_only_rejected_on_ema",
			feat:     FeatureSpec{Type: "ema", GateBehavior: "window_only"},
			wantCode: "INVALID_FEATURE_GATE_BEHAVIOR",
		},
		{
			name:     "window_only_rejected_on_quantile",
			feat:     FeatureSpec{Type: "quantile", GateBehavior: "window_only"},
			wantCode: "INVALID_FEATURE_GATE_BEHAVIOR",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &Contract{
				ID:        "bad_" + tc.name,
				Execution: ExecutionSpec{Profile: execctx.ProfileDetect},
				Models: map[string]ModelSpec{
					"m": {
						Entity:   "u",
						Features: map[string]FeatureSpec{"f": tc.feat},
					},
				},
			}
			rep := ValidateContract(c)
			assert.False(t, rep.Valid, "expected validation failure for %s", tc.name)
			assert.True(t, hasIssueCode(rep, tc.wantCode), "expected issue %s, got %+v", tc.wantCode, rep.Issues)
		})
	}
}
