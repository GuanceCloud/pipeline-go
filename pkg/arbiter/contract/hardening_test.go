// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package contract

import (
	"testing"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/state"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

func TestHardening_P1_12_StrictTTLMode(t *testing.T) {
	for _, valid := range []struct {
		in   string
		want string
	}{
		{"", ""},
		{"none", "none"},
		{"fixed", "fixed"},
		{"FIXED", "fixed"},
		{"Sliding", "sliding"},
		{"  SLIDING ", "sliding"},
	} {
		got, err := ParseTTLMode(valid.in)
		if err != nil {
			t.Errorf("ParseTTLMode(%q) unexpected error: %v", valid.in, err)
		}
		if got != valid.want {
			t.Errorf("ParseTTLMode(%q) = %q, want %q", valid.in, got, valid.want)
		}
	}

	for _, bad := range []string{"absolute", "ABSOLUTE", "expire", "ttl", "unknown"} {
		if _, err := ParseTTLMode(bad); err == nil {
			t.Errorf("ParseTTLMode(%q) expected error, got nil", bad)
		}
		c := &Contract{
			ID:        "bad_ttl_mode",
			Execution: ExecutionSpec{Profile: execctx.ProfileDetect},
			State:     StateSpec{TTL: "1h", TTLMode: bad},
		}
		r := ValidateContract(c)
		if r.Valid || !hasIssueCode(r, "INVALID_STATE_TTL_MODE") {
			t.Errorf("ValidateContract(ttl_mode=%q) expected INVALID_STATE_TTL_MODE, got: %+v", bad, r)
		}
	}
}

func TestHardening_P1_13_StrictYAMLAndJSONParsing(t *testing.T) {
	t.Run("yaml_rejects_unknown_field", func(t *testing.T) {
		yamlData := `
id: test_unknown
execution:
  profile: detect
unknown_top_level: true
`
		if _, err := ParseYAML([]byte(yamlData)); err == nil {
			t.Fatal("ParseYAML must reject unknown fields with UnmarshalStrict")
		}
	})

	t.Run("yaml_accepts_strict_schema", func(t *testing.T) {
		yamlData := `
id: test_strict_schema
execution:
  profile: detect
models:
  m1:
    entity: user
    strict_schema: true
    features:
      x:
        type: numeric_stats
`
		c, err := ParseYAML([]byte(yamlData))
		if err != nil {
			t.Fatalf("ParseYAML failed: %v", err)
		}
		if !c.Models["m1"].StrictSchema {
			t.Fatal("expected StrictSchema=true")
		}
	})

	t.Run("json_rejects_unknown_field_and_trailing_tokens", func(t *testing.T) {
		unknownJSON := `{"id":"x","execution":{"profile":"detect"},"bogus":1}`
		if _, err := ParseJSON([]byte(unknownJSON)); err == nil {
			t.Fatal("ParseJSON must reject unknown fields")
		}

		trailingJSON := `{"id":"x","execution":{"profile":"detect"}}{"extra":true}`
		if _, err := ParseJSON([]byte(trailingJSON)); err == nil {
			t.Fatal("ParseJSON must reject trailing JSON tokens")
		}
	})
}

func TestHardening_P0_06_GateSpecValidation(t *testing.T) {
	t.Run("rejects_unsupported_gate_fields", func(t *testing.T) {
		cases := []struct {
			name string
			gate *GateSpec
		}{
			{"skip_on_alert", &GateSpec{SkipOnAlert: true}},
			{"min_interval", &GateSpec{MinInterval: "5m"}},
			{"quarantine_ttl", &GateSpec{QuarantineTTL: "1h"}},
		}
		for _, tc := range cases {
			c := &Contract{
				ID:        "gate_" + tc.name,
				Execution: ExecutionSpec{Profile: execctx.ProfileDetect},
				Models: map[string]ModelSpec{
					"m": {Entity: "user", Gate: tc.gate},
				},
			}
			r := ValidateContract(c)
			if r.Valid || !hasIssueCode(r, "UNSUPPORTED_GATE_FIELD") {
				t.Errorf("%s: expected UNSUPPORTED_GATE_FIELD, got %+v", tc.name, r)
			}
		}
	})

	t.Run("validates_gate_mode", func(t *testing.T) {
		for _, okMode := range []string{"", "normal", "readonly", "block"} {
			c := &Contract{
				ID:        "mode_ok",
				Execution: ExecutionSpec{Profile: execctx.ProfileDetect},
				Models: map[string]ModelSpec{
					"m": {Entity: "user", Gate: &GateSpec{Mode: okMode}},
				},
			}
			if r := ValidateContract(c); !r.Valid {
				t.Errorf("mode=%q expected valid, got %+v", okMode, r.Issues)
			}
		}
		for _, badMode := range []string{"auto", "disabled", "read_only", "permissive"} {
			c := &Contract{
				ID:        "mode_bad",
				Execution: ExecutionSpec{Profile: execctx.ProfileDetect},
				Models: map[string]ModelSpec{
					"m": {Entity: "user", Gate: &GateSpec{Mode: badMode}},
				},
			}
			r := ValidateContract(c)
			if r.Valid || !hasIssueCode(r, "INVALID_GATE_MODE") {
				t.Errorf("mode=%q expected INVALID_GATE_MODE, got %+v", badMode, r)
			}
		}
	})

	t.Run("explicit_zero_max_anomaly_score_and_weight_preserved", func(t *testing.T) {
		yamlData := `
id: zero_vals
execution:
  profile: detect
models:
  m:
    entity: user
    gate:
      mode: normal
      max_anomaly_score: 0
    features:
      f1:
        type: numeric_stats
        weight: 0
`
		c, err := ParseYAML([]byte(yamlData))
		if err != nil {
			t.Fatalf("ParseYAML failed: %v", err)
		}
		if r := ValidateContract(c); !r.Valid {
			t.Fatalf("expected valid contract, got %+v", r.Issues)
		}
		if c.Models["m"].Gate.MaxAnomalyScore == nil || *c.Models["m"].Gate.MaxAnomalyScore != 0.0 {
			t.Fatalf("expected explicit MaxAnomalyScore=0, got %v", c.Models["m"].Gate.MaxAnomalyScore)
		}
		if c.Models["m"].Features["f1"].Weight == nil || *c.Models["m"].Features["f1"].Weight != 0.0 {
			t.Fatalf("expected explicit Weight=0, got %v", c.Models["m"].Features["f1"].Weight)
		}
	})
}

func TestHardening_P1_14_ConflictingAliasesAndSafeCeilDiv(t *testing.T) {
	conflicts := []struct {
		name string
		f    FeatureSpec
	}{
		{"buckets_vs_num_buckets", FeatureSpec{Type: "rolling_window", Buckets: 1, NumBuckets: 10}},
		{"exact_vs_exact_threshold", FeatureSpec{Type: "rolling_distinct", Buckets: 4, Exact: 16, ExactThreshold: 32, P: 8}},
		{"p_vs_precision", FeatureSpec{Type: "rolling_distinct", Buckets: 4, Exact: 16, P: 8, Precision: 10}},
		{"max_categories_vs_max_entries", FeatureSpec{Type: "category_freq", MaxCategories: 10, MaxEntries: 20}},
	}
	for _, tc := range conflicts {
		c := &Contract{
			ID:        "conflict_" + tc.name,
			Execution: ExecutionSpec{Profile: execctx.ProfileDetect},
			Models: map[string]ModelSpec{
				"m": {
					Entity:   "user",
					Features: map[string]FeatureSpec{"f": tc.f},
				},
			},
		}
		r := ValidateContract(c)
		if r.Valid || !hasIssueCode(r, "MODEL_FEATURE_ALIAS_CONFLICT") {
			t.Errorf("%s: expected MODEL_FEATURE_ALIAS_CONFLICT, got %+v", tc.name, r)
		}
	}

	// Safe CeilDiv checks including near-MaxInt64 without overflow.
	if got := CeilDiv(7*60*1000, 5*60*1000); got != 2 {
		t.Errorf("CeilDiv(7m, 5m) = %d, want 2", got)
	}
	const huge = int64(1<<62) + 1
	if got := CeilDiv(huge, huge); got != 1 {
		t.Errorf("CeilDiv(huge, huge) = %d, want 1", got)
	}
}

func TestHardening_P1_15_ParseDurationMaxCapAndOverflow(t *testing.T) {
	// 100y exact boundary succeeds.
	if ms, err := ParseDurationMS("36500d"); err != nil || ms != MaxDurationMS {
		t.Fatalf("ParseDurationMS(36500d) = (%d, %v), want (%d, nil)", ms, err, MaxDurationMS)
	}

	overflows := []string{
		"36501d",
		"36500d1ms",
		"106751991167d",
		"106751991167.5d",
		"1e20d",
		"999999999999999999.0d",
		"1000000h", // > 114 years > 100 years
		"-36501d",
	}
	for _, raw := range overflows {
		if ms, err := ParseDurationMS(raw); err == nil {
			t.Errorf("ParseDurationMS(%q) expected overflow/cap error, got %d", raw, ms)
		}
	}
}

func TestHardening_P01_FirstStringArgAndClampQuotaAndDigest(t *testing.T) {
	t.Run("firstStringArg_matches_real_param_names", func(t *testing.T) {
		noNormFn := func(name string) *runtimev2.Fn {
			return &runtimev2.Fn{
				Desc: runtimev2.FnDesc{Name: name},
				CallCheck: func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
					return nil
				},
				Call: func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
					return nil
				},
			}
		}
		fns := map[string]*runtimev2.Fn{
			"win_sum":           noNormFn("win_sum"),
			"win_uniq":          noNormFn("win_uniq"),
			"model_eval":        noNormFn("model_eval"),
			"model_eval_update": noNormFn("model_eval_update"),
			"model_drift":       noNormFn("model_drift"),
			"signal_emit":       noNormFn("signal_emit"),
		}
		c := &Contract{
			ID:        "named_arg_check",
			Execution: ExecutionSpec{Profile: execctx.ProfileDetect},
			Windows: map[string]WindowSpec{
				"w_ok": {Type: "sum", Duration: "5m", Resolution: "1m"},
			},
			Models: map[string]ModelSpec{
				"m_ok": {Entity: "user"},
			},
			Drifts: map[string]DriftSpec{
				"d_ok": {Model: "m_ok", Left: "l", Right: "r"},
			},
			Outputs: OutputSpec{
				Signals: map[string]SignalSpec{
					"s_ok": {MaxHops: 1},
				},
			},
		}

		badScript := `
win_sum(delta=1.0, view_name="missing_win")
win_uniq(member="x", view_name="missing_uniq")
model_eval(obs={}, model_name="missing_model")
model_eval_update(obs={}, model_name="missing_model_upd")
model_drift(left_entity="a", drift_name="missing_drift")
signal_emit(severity="high", signal_name="missing_signal")
`
		r := CheckScript(c, badScript, fns)
		if r.Valid {
			t.Fatal("expected named-arg unknown references to fail CheckScript")
		}
		for _, code := range []string{
			"UNKNOWN_WINDOW_REF",
			"UNKNOWN_MODEL_REF",
			"UNKNOWN_DRIFT_REF",
			"UNKNOWN_SIGNAL_REF",
		} {
			if !hasIssueCode(r, code) {
				t.Errorf("expected issue code %s, got %+v", code, r.Issues)
			}
		}

		goodScript := `
win_sum(delta=1.0, view_name="w_ok")
win_uniq(member="x", view_name="w_ok")
model_eval(obs={}, model_name="m_ok")
model_eval_update(obs={}, model_name="m_ok")
model_drift(left_entity="a", drift_name="d_ok")
signal_emit(severity="high", signal_name="s_ok")
`
		if gr := CheckScript(c, goodScript, fns); !gr.Valid {
			t.Fatalf("expected valid named-arg script to pass, got %+v", gr.Issues)
		}
	})

	t.Run("clamp_quota_can_only_shrink", func(t *testing.T) {
		storeQ := state.QuotaConfig{
			MaxKeyBytes:          256,
			MaxValueBytes:        16384,
			MaxKeysPerPartition:  10000,
			MaxBytesPerPartition: 10 * 1024 * 1024,
		}
		tenantQ := &state.QuotaConfig{
			MaxKeyBytes:          128,
			MaxValueBytes:        32768, // larger than store -> clamped to 16384
			MaxKeysPerPartition:  5000,
			MaxBytesPerPartition: 4 * 1024 * 1024,
		}

		// User contract tries to expand beyond tenant/store ceiling -> clamped!
		expandContract := &Contract{
			State: StateSpec{
				MaxKeys:  999999,
				MaxBytes: 999 * 1024 * 1024,
			},
		}
		got := ClampQuota(storeQ, tenantQ, expandContract)
		if got.MaxKeyBytes != 128 || got.MaxValueBytes != 16384 || got.MaxKeysPerPartition != 5000 || got.MaxBytesPerPartition != 4*1024*1024 {
			t.Fatalf("unexpected clamped quota on expansion attempt: %+v", got)
		}

		// User contract shrinks below tenant/store ceiling -> honored!
		shrinkContract := &Contract{
			State: StateSpec{
				MaxKeys:  200,
				MaxBytes: 512 * 1024,
			},
		}
		got = ClampQuota(storeQ, tenantQ, shrinkContract)
		if got.MaxKeyBytes != 128 || got.MaxValueBytes != 16384 || got.MaxKeysPerPartition != 200 || got.MaxBytesPerPartition != 512*1024 {
			t.Fatalf("unexpected clamped quota on shrink: %+v", got)
		}

		// Zero store bounds fall back to DefaultQuotaConfig before clamping.
		def := state.DefaultQuotaConfig()
		got = ClampQuota(state.QuotaConfig{}, nil, nil)
		if got != def {
			t.Fatalf("expected DefaultQuotaConfig %+v, got %+v", def, got)
		}
	})

	t.Run("contract_digest_deterministic", func(t *testing.T) {
		var nilC *Contract
		if nilC.Digest() != "" {
			t.Fatalf("expected empty digest for nil contract")
		}
		c1 := &Contract{
			ID:        "r1",
			Version:   1,
			Execution: ExecutionSpec{Profile: execctx.ProfileDetect},
			Windows: map[string]WindowSpec{
				"b": {Type: "sum", Duration: "5m", Resolution: "1m"},
				"a": {Type: "sum", Duration: "5m", Resolution: "1m"},
			},
		}
		c2 := &Contract{
			ID:        "r1",
			Version:   1,
			Execution: ExecutionSpec{Profile: execctx.ProfileDetect},
			Windows: map[string]WindowSpec{
				"a": {Type: "sum", Duration: "5m", Resolution: "1m"},
				"b": {Type: "sum", Duration: "5m", Resolution: "1m"},
			},
		}
		if c1.Digest() == "" || c1.Digest() != c2.Digest() {
			t.Fatalf("expected deterministic equal digests: %q vs %q", c1.Digest(), c2.Digest())
		}
		c2.Version = 2
		if c1.Digest() == c2.Digest() {
			t.Fatalf("expected different digest when contract changes")
		}
	})
}
