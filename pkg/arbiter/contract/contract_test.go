// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package contract

import (
	"fmt"
	"strings"
	"testing"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

func hasIssueCode(r *CheckReport, code string) bool {
	if r == nil {
		return false
	}
	for _, iss := range r.Issues {
		if iss.Code == code {
			return true
		}
	}
	return false
}

func mockAllowedFuncs() map[string]*runtimev2.Fn {
	makeFn := func(name string, params ...*runtimev2.Param) *runtimev2.Fn {
		desc := runtimev2.FnDesc{
			Name:   name,
			Params: params,
		}
		return &runtimev2.Fn{
			Desc: desc,
			CallCheck: func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
				return runtimev2.CheckPassParam(ctx, expr, desc.Params)
			},
			Call: func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
				return nil
			},
		}
	}

	optAny := func(name string) *runtimev2.Param {
		return &runtimev2.Param{
			Name: name,
			Typs: ast.AllTyp(),
			Val:  func() any { return nil },
		}
	}
	reqStr := func(name string) *runtimev2.Param {
		return &runtimev2.Param{
			Name: name,
			Typs: []ast.DType{ast.String},
		}
	}

	return map[string]*runtimev2.Fn{
		"win_sum":           makeFn("win_sum", reqStr("name"), optAny("key"), optAny("delta")),
		"win_uniq":          makeFn("win_uniq", reqStr("name"), optAny("key"), optAny("member")),
		"model_eval":        makeFn("model_eval", reqStr("name"), optAny("features")),
		"model_eval_update": makeFn("model_eval_update", reqStr("name"), optAny("features")),
		"model_drift":       makeFn("model_drift", reqStr("name"), optAny("opts")),
		"signal_emit":       makeFn("signal_emit", reqStr("name"), optAny("payload")),
		"state_get":         makeFn("state_get", reqStr("key")),
		"state_put":         makeFn("state_put", reqStr("key"), optAny("value")),
		"state_del":         makeFn("state_del", reqStr("key")),
		"http_request":      makeFn("http_request", reqStr("method"), reqStr("url")),
		"call_func":         makeFn("call_func", reqStr("name"), optAny("kwargs")),
		"trigger":           makeFn("trigger", optAny("result"), optAny("status")),
	}
}

func TestParseDurationMS(t *testing.T) {
	valid := []struct {
		in   string
		want int64
	}{
		{"500ms", 500},
		{"5s", 5000},
		{"5m", 5 * 60 * 1000},
		{"1h", 3600 * 1000},
		{"24h", 24 * 3600 * 1000},
		{"7d", 7 * 24 * 3600 * 1000},
		{"90d", 90 * 24 * 3600 * 1000},
		{"1d12h", 36 * 3600 * 1000},
		{"1.5d", 36 * 3600 * 1000},
		{"0d", 0},
		{"-2d", -2 * 24 * 3600 * 1000},
		{" 10m ", 10 * 60 * 1000},
	}

	for _, tc := range valid {
		got, err := ParseDurationMS(tc.in)
		if err != nil {
			t.Errorf("ParseDurationMS(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseDurationMS(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"",
		"   ",
		"d",
		".d",
		"7dd",
		"7d1d",
		"7d-1h",
		"1h2d",
		"abc",
		"10x",
		"1.2.3d",
	}
	for _, in := range invalid {
		if _, err := ParseDurationMS(in); err == nil {
			t.Errorf("ParseDurationMS(%q) expected error, got nil", in)
		}
	}
}

func TestParseYAMLValidSIEMContract(t *testing.T) {
	yamlData := `
id: siem_ssh_bruteforce
version: 3
state_epoch: 2
execution:
  profile: detect
  trigger: event
  interval: 1m
  allowed_lateness: 5m
state:
  ttl: 7d
  ttl_mode: sliding
  max_keys: 50000
  max_bytes: 67108864
windows:
  failed_logins_24h:
    type: sum
    duration: 24h
    resolution: 5m
    group_by: src_ip
  distinct_targets_1h:
    type: exact_distinct
    duration: 1h
    resolution: 5m
    max_members: 10000
    dedup_by: event_id
    group_by: src_ip
outputs:
  signals:
    ssh_bruteforce:
      cooldown: 15m
      stage: 1
      max_hops: 2
`
	c, err := ParseYAML([]byte(yamlData))
	if err != nil {
		t.Fatalf("ParseYAML failed: %v", err)
	}
	if c.ID != "siem_ssh_bruteforce" || c.Version != 3 || c.StateEpoch != 2 {
		t.Fatalf("unexpected contract metadata: %+v", c)
	}
	if c.Execution.Profile != execctx.ProfileDetect {
		t.Fatalf("unexpected profile: %q", c.Execution.Profile)
	}
	if len(c.Windows) != 2 || c.Windows["distinct_targets_1h"].MaxMembers != 10000 {
		t.Fatalf("unexpected windows: %+v", c.Windows)
	}
	if c.Outputs.Signals["ssh_bruteforce"].MaxHops != 2 {
		t.Fatalf("unexpected signals: %+v", c.Outputs.Signals)
	}

	report := ValidateContract(c)
	if !report.Valid {
		t.Fatalf("expected valid SIEM contract, got issues: %+v", report.Issues)
	}
}

func TestParseYAMLAndJSONValidUEBAContract(t *testing.T) {
	yamlData := `
id: ueba_lateral_movement
version: 1
state_epoch: 1
execution:
  profile: detect
  trigger: event
  allowed_lateness: 10m
state:
  ttl: 90d
  ttl_mode: sliding
  max_keys: 100000
  max_bytes: 134217728
models:
  user_access:
    entity: user
    fallback:
      peer_group: department
      tenant_baseline: true
      min_entity_samples: 30
      order: [entity, peer_group, tenant]
    features:
      dest_country:
        type: category_freq
        field: geo.country
        max_categories: 256
      unique_hosts_24h:
        type: rolling_distinct
        buckets: 24
        exact: 64
        p: 10
      login_rate_24h:
        type: rolling_window
        duration: 24h
        resolution: 5m
    gate:
      mode: normal
      max_anomaly_score: 0.85
      cold_bypass: true
drifts:
  country_shift:
    model: user_access
    left: baseline_30d
    right: recent_24h
    features: [dest_country]
    min_samples: 50
outputs:
  signals:
    ueba_anomaly:
      cooldown: 30m
      stage: 1
      max_hops: 1
`
	c, err := ParseYAML([]byte(yamlData))
	if err != nil {
		t.Fatalf("ParseYAML UEBA failed: %v", err)
	}
	report := ValidateContract(c)
	if !report.Valid {
		t.Fatalf("expected valid UEBA YAML contract, got issues: %+v", report.Issues)
	}

	jsonData := `{
  "id": "ueba_json_rule",
  "version": 2,
  "state_epoch": 1,
  "execution": {"profile": "replay", "interval": "5m"},
  "models": {
    "svc_profile": {
      "entity": "service",
      "features": {
        "caller_cardinality": {
          "type": "rolling_distinct",
          "duration": "12h",
          "resolution": "1h",
          "exact": 256,
          "p": 8
        }
      }
    }
  },
  "outputs": {
    "signals": {
      "svc_spike": {"cooldown": "10m", "stage": 1, "max_hops": 2}
    }
  }
}`
	jc, err := ParseJSON([]byte(jsonData))
	if err != nil {
		t.Fatalf("ParseJSON failed: %v", err)
	}
	jReport := ValidateContract(jc)
	if !jReport.Valid {
		t.Fatalf("expected valid UEBA JSON contract, got issues: %+v", jReport.Issues)
	}

	if _, err := ParseYAML([]byte("   ")); err == nil {
		t.Fatal("expected error for empty YAML")
	}
	if _, err := ParseJSON([]byte("")); err == nil {
		t.Fatal("expected error for empty JSON")
	}
}

func TestValidateContractProfiles(t *testing.T) {
	for _, p := range []execctx.ExecutionProfile{
		execctx.ProfileLegacy,
		execctx.ProfileDetect,
		execctx.ProfileJudge,
		execctx.ProfileReplay,
		execctx.ProfileShadow,
	} {
		c := &Contract{
			ID:        "p_" + string(p),
			Execution: ExecutionSpec{Profile: p},
		}
		r := ValidateContract(c)
		if !r.Valid {
			t.Errorf("expected profile %q to be valid, got issues: %+v", p, r.Issues)
		}
	}

	invalid := &Contract{
		ID:        "p_bad",
		Execution: ExecutionSpec{Profile: execctx.ExecutionProfile("superuser")},
	}
	r := ValidateContract(invalid)
	if r.Valid || !hasIssueCode(r, "INVALID_PROFILE") {
		t.Fatalf("expected INVALID_PROFILE error, got: %+v", r)
	}
}

func TestValidateContractOversizedBucketsAndExactDistinct(t *testing.T) {
	t.Run("sum_window_exceeds_288_buckets", func(t *testing.T) {
		c := &Contract{
			ID:        "oversized_sum",
			Execution: ExecutionSpec{Profile: execctx.ProfileDetect},
			Windows: map[string]WindowSpec{
				"too_fine": {
					Type:       "sum",
					Duration:   "7d",
					Resolution: "5m", // 2016 buckets > 288
				},
			},
		}
		r := ValidateContract(c)
		if r.Valid || !hasIssueCode(r, "WINDOW_BUCKETS_EXCEEDED") {
			t.Fatalf("expected WINDOW_BUCKETS_EXCEEDED, got: %+v", r)
		}
	})

	t.Run("sum_window_289_buckets_rejected", func(t *testing.T) {
		c := &Contract{
			ID:        "boundary_289",
			Execution: ExecutionSpec{Profile: execctx.ProfileDetect},
			Windows: map[string]WindowSpec{
				"w289": {
					Type:       "sum",
					Duration:   "24h5m",
					Resolution: "5m",
				},
			},
		}
		r := ValidateContract(c)
		if r.Valid || !hasIssueCode(r, "WINDOW_BUCKETS_EXCEEDED") {
			t.Fatalf("expected WINDOW_BUCKETS_EXCEEDED for 289 buckets, got: %+v", r)
		}
	})

	t.Run("exact_distinct_bounds", func(t *testing.T) {
		for _, members := range []int{0, -1, 10001} {
			c := &Contract{
				ID:        fmt.Sprintf("ed_%d", members),
				Execution: ExecutionSpec{Profile: execctx.ProfileDetect},
				Windows: map[string]WindowSpec{
					"u": {
						Type:       "exact_distinct",
						Duration:   "1h",
						MaxMembers: members,
					},
				},
			}
			r := ValidateContract(c)
			if r.Valid || !hasIssueCode(r, "WINDOW_MAX_MEMBERS_INVALID") {
				t.Fatalf("max_members=%d expected WINDOW_MAX_MEMBERS_INVALID, got: %+v", members, r)
			}
		}
	})

	t.Run("rolling_window_exceeds_288_buckets", func(t *testing.T) {
		c := &Contract{
			ID:        "rw_oversized",
			Execution: ExecutionSpec{Profile: execctx.ProfileDetect},
			Models: map[string]ModelSpec{
				"m1": {
					Entity: "host",
					Features: map[string]FeatureSpec{
						"rw": {
							Type:    "rolling_window",
							Buckets: 289,
						},
					},
				},
			},
		}
		r := ValidateContract(c)
		if r.Valid || !hasIssueCode(r, "MODEL_ROLLING_WINDOW_BUCKETS_EXCEEDED") {
			t.Fatalf("expected MODEL_ROLLING_WINDOW_BUCKETS_EXCEEDED, got: %+v", r)
		}
	})
}

func TestValidateContractModelCategoryFreqAndRollingDistinctCap(t *testing.T) {
	t.Run("category_freq_over_256", func(t *testing.T) {
		c := &Contract{
			ID:        "cat_over",
			Execution: ExecutionSpec{Profile: execctx.ProfileDetect},
			Models: map[string]ModelSpec{
				"m1": {
					Entity: "user",
					Features: map[string]FeatureSpec{
						"ua": {
							Type:          "category_freq",
							MaxCategories: 257,
						},
					},
				},
			},
		}
		r := ValidateContract(c)
		if r.Valid || !hasIssueCode(r, "MODEL_CATEGORY_FREQ_EXCEEDED") {
			t.Fatalf("expected MODEL_CATEGORY_FREQ_EXCEEDED, got: %+v", r)
		}
	})

	t.Run("rolling_distinct_hll_product_exceeds_24576", func(t *testing.T) {
		c := &Contract{
			ID:        "rd_hll_over",
			Execution: ExecutionSpec{Profile: execctx.ProfileDetect},
			Models: map[string]ModelSpec{
				"m1": {
					Entity: "user",
					Features: map[string]FeatureSpec{
						"hosts": {
							Type:    "rolling_distinct",
							Buckets: 25, // 25 * max(64*8, 1<<10) = 25 * 1024 = 25600 > 24576
							Exact:   64,
							P:       10,
						},
					},
				},
			},
		}
		r := ValidateContract(c)
		if r.Valid || !hasIssueCode(r, "MODEL_ROLLING_DISTINCT_BUDGET_EXCEEDED") {
			t.Fatalf("expected MODEL_ROLLING_DISTINCT_BUDGET_EXCEEDED, got: %+v", r)
		}
	})

	t.Run("rolling_distinct_exact_product_exceeds_24576", func(t *testing.T) {
		c := &Contract{
			ID:        "rd_exact_over",
			Execution: ExecutionSpec{Profile: execctx.ProfileDetect},
			Models: map[string]ModelSpec{
				"m1": {
					Entity: "user",
					Features: map[string]FeatureSpec{
						"hosts": {
							Type:    "rolling_distinct",
							Buckets: 13, // 13 * max(256*8, 1<<8) = 13 * 2048 = 26624 > 24576
							Exact:   256,
							P:       8,
						},
					},
				},
			},
		}
		r := ValidateContract(c)
		if r.Valid || !hasIssueCode(r, "MODEL_ROLLING_DISTINCT_BUDGET_EXCEEDED") {
			t.Fatalf("expected MODEL_ROLLING_DISTINCT_BUDGET_EXCEEDED, got: %+v", r)
		}
	})

	t.Run("rolling_distinct_duration_resolution_exceeds_24576", func(t *testing.T) {
		c := &Contract{
			ID:        "rd_dur_over",
			Execution: ExecutionSpec{Profile: execctx.ProfileDetect},
			Models: map[string]ModelSpec{
				"m1": {
					Entity: "user",
					Features: map[string]FeatureSpec{
						"hosts": {
							Type:       "rolling_distinct",
							Duration:   "48h",
							Resolution: "1h", // 48 * 1024 = 49152 > 24576
							Exact:      32,
							P:          10,
						},
					},
				},
			},
		}
		r := ValidateContract(c)
		if r.Valid || !hasIssueCode(r, "MODEL_ROLLING_DISTINCT_BUDGET_EXCEEDED") {
			t.Fatalf("expected MODEL_ROLLING_DISTINCT_BUDGET_EXCEEDED, got: %+v", r)
		}
	})

	t.Run("rolling_distinct_p_overflow_rejected", func(t *testing.T) {
		c := &Contract{
			ID:        "rd_p_huge",
			Execution: ExecutionSpec{Profile: execctx.ProfileDetect},
			Models: map[string]ModelSpec{
				"m1": {
					Entity: "user",
					Features: map[string]FeatureSpec{
						"hosts": {
							Type:    "rolling_distinct",
							Buckets: 1,
							P:       30,
						},
					},
				},
			},
		}
		r := ValidateContract(c)
		if r.Valid || !hasIssueCode(r, "MODEL_ROLLING_DISTINCT_BUDGET_EXCEEDED") {
			t.Fatalf("expected MODEL_ROLLING_DISTINCT_BUDGET_EXCEEDED for p=30, got: %+v", r)
		}
	})

	t.Run("modeling_alias_fields_enforced", func(t *testing.T) {
		c := &Contract{
			ID:        "alias_over",
			Execution: ExecutionSpec{Profile: execctx.ProfileDetect},
			Models: map[string]ModelSpec{
				"m1": {
					Entity: "user",
					Features: map[string]FeatureSpec{
						"cat": {
							Type:       "category_freq",
							MaxEntries: 300,
						},
						"rd": {
							Type:           "rolling_distinct",
							NumBuckets:     25,
							ExactThreshold: 64,
							Precision:      10,
						},
					},
				},
			},
		}
		r := ValidateContract(c)
		if r.Valid || !hasIssueCode(r, "MODEL_CATEGORY_FREQ_EXCEEDED") || !hasIssueCode(r, "MODEL_ROLLING_DISTINCT_BUDGET_EXCEEDED") {
			t.Fatalf("expected alias bounds enforcement, got: %+v", r)
		}
	})
}

func TestValidateContractSignalAntiLoop(t *testing.T) {
	c := &Contract{
		ID:        "sig_loop",
		Execution: ExecutionSpec{Profile: execctx.ProfileDetect},
		Outputs: OutputSpec{
			Signals: map[string]SignalSpec{
				"cascading": {
					Cooldown: "5m",
					Stage:    2,
					MaxHops:  3,
				},
			},
		},
	}
	r := ValidateContract(c)
	if r.Valid || !hasIssueCode(r, "SIGNAL_MAX_HOPS_EXCEEDED") {
		t.Fatalf("expected SIGNAL_MAX_HOPS_EXCEEDED, got: %+v", r)
	}
}

func TestValidateContractJudgeWriteBan(t *testing.T) {
	t.Run("judge_forbids_state_writes", func(t *testing.T) {
		c := &Contract{
			ID:        "judge_state",
			Execution: ExecutionSpec{Profile: execctx.ProfileJudge},
			State: StateSpec{
				TTL:     "1h",
				MaxKeys: 1000,
			},
		}
		r := ValidateContract(c)
		if r.Valid || !hasIssueCode(r, "JUDGE_STATE_WRITE_FORBIDDEN") {
			t.Fatalf("expected JUDGE_STATE_WRITE_FORBIDDEN, got: %+v", r)
		}
	})

	t.Run("judge_forbids_gate_writes", func(t *testing.T) {
		c := &Contract{
			ID:        "judge_gate",
			Execution: ExecutionSpec{Profile: execctx.ProfileJudge},
			Models: map[string]ModelSpec{
				"login_model": {
					Entity: "user",
					Gate: &GateSpec{
						MaxAnomalyScore: Float64Ptr(0.9),
					},
				},
			},
		}
		r := ValidateContract(c)
		if r.Valid || !hasIssueCode(r, "JUDGE_GATE_WRITE_FORBIDDEN") {
			t.Fatalf("expected JUDGE_GATE_WRITE_FORBIDDEN, got: %+v", r)
		}
	})

	t.Run("judge_allows_readonly_model_without_state", func(t *testing.T) {
		allow := false
		c := &Contract{
			ID:        "judge_clean",
			Execution: ExecutionSpec{Profile: execctx.ProfileJudge},
			Models: map[string]ModelSpec{
				"login_model": {
					Entity: "user",
					Gate: &GateSpec{
						AllowUpdate: &allow,
					},
				},
			},
		}
		r := ValidateContract(c)
		if !r.Valid {
			t.Fatalf("expected clean judge contract to pass, got: %+v", r.Issues)
		}
	})
}

func TestCheckScriptReferenceIntegrityAndProfileEnforcement(t *testing.T) {
	fns := mockAllowedFuncs()

	detectContract := &Contract{
		ID:        "detect_rule",
		Execution: ExecutionSpec{Profile: execctx.ProfileDetect},
		Windows: map[string]WindowSpec{
			"fail_5m":   {Type: "sum", Duration: "5m", Resolution: "1m"},
			"uniq_host": {Type: "exact_distinct", Duration: "1h", MaxMembers: 500},
		},
		Models: map[string]ModelSpec{
			"user_baseline": {
				Entity: "user",
				Features: map[string]FeatureSpec{
					"country": {Type: "category_freq", MaxCategories: 64},
				},
			},
		},
		Drifts: map[string]DriftSpec{
			"country_drift": {Model: "user_baseline", Left: "7d", Right: "1d", Features: []string{"country"}},
		},
		Outputs: OutputSpec{
			Signals: map[string]SignalSpec{
				"high_risk": {Cooldown: "10m", Stage: 1, MaxHops: 2},
			},
		},
	}

	t.Run("valid_detect_script", func(t *testing.T) {
		script := `
cnt = win_sum("fail_5m", "10.0.0.1", 1)
hosts = win_uniq("uniq_host", "alice", "h1")
score = model_eval_update("user_baseline", {"country": "US"})
drift = model_drift("country_drift", {})
if cnt > 10 {
    signal_emit("high_risk", {"score": score})
}
`
		r := CheckScript(detectContract, script, fns)
		if !r.Valid {
			t.Fatalf("expected valid script, got issues: %+v", r.Issues)
		}
	})

	t.Run("unknown_window_model_drift_signal_refs", func(t *testing.T) {
		script := `
a = win_sum("ghost_sum", "k", 1)
b = win_uniq(name="ghost_uniq", key="k", member="m")
c = model_eval("ghost_model", {})
d = model_eval_update("ghost_model_2", {})
e = model_drift("ghost_drift", {})
signal_emit("ghost_signal", {})
`
		r := CheckScript(detectContract, script, fns)
		if r.Valid {
			t.Fatal("expected invalid report for unknown references")
		}
		for _, code := range []string{
			"UNKNOWN_WINDOW_REF",
			"UNKNOWN_MODEL_REF",
			"UNKNOWN_DRIFT_REF",
			"UNKNOWN_SIGNAL_REF",
		} {
			if !hasIssueCode(r, code) {
				t.Errorf("expected issue code %s, got: %+v", code, r.Issues)
			}
		}
	})

	t.Run("judge_forbids_write_and_external_funcs", func(t *testing.T) {
		judgeContract := &Contract{
			ID:        "judge_rule",
			Execution: ExecutionSpec{Profile: execctx.ProfileJudge},
			Models: map[string]ModelSpec{
				"user_baseline": {Entity: "user"},
			},
			Outputs: OutputSpec{
				Signals: map[string]SignalSpec{
					"high_risk": {MaxHops: 1},
				},
			},
		}

		// Clean read-only judge script passes.
		okScript := `
v = state_get("k")
s = model_eval("user_baseline", {})
trigger(s, "high")
`
		if r := CheckScript(judgeContract, okScript, fns); !r.Valid {
			t.Fatalf("expected read-only judge script to pass, got: %+v", r.Issues)
		}

		bannedScripts := map[string]string{
			"state_put":         `state_put("k", 1)`,
			"state_del":         `state_del("k")`,
			"model_eval_update": `model_eval_update("user_baseline", {})`,
			"signal_emit":       `signal_emit("high_risk", {})`,
			"http_request":      `http_request("GET", "https://example.com")`,
			"call_func":         `call_func("my_fn", {})`,
		}
		for fnName, sc := range bannedScripts {
			r := CheckScript(judgeContract, sc, fns)
			if r.Valid || !hasIssueCode(r, "JUDGE_FUNC_FORBIDDEN") {
				t.Errorf("judge calling %s expected JUDGE_FUNC_FORBIDDEN, got: %+v", fnName, r)
			}
		}
	})

	t.Run("syntax_error_reported", func(t *testing.T) {
		r := CheckScript(detectContract, `if x == {`, fns)
		if r.Valid || !hasIssueCode(r, "SCRIPT_PARSE_ERROR") {
			t.Fatalf("expected SCRIPT_PARSE_ERROR, got: %+v", r)
		}
	})

	t.Run("ast_depth_limit_exceeded", func(t *testing.T) {
		depth := MaxASTDepth + 10
		script := "x = " + strings.Repeat("(", depth) + "1" + strings.Repeat(")", depth)
		r := CheckScript(detectContract, script, fns)
		if r.Valid || !hasIssueCode(r, "AST_DEPTH_LIMIT_EXCEEDED") {
			t.Fatalf("expected AST_DEPTH_LIMIT_EXCEEDED, got: %+v", r)
		}
	})

	t.Run("ast_node_limit_exceeded", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("x = [")
		for i := 0; i < MaxASTNodes+5; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteByte('1')
		}
		sb.WriteByte(']')
		r := CheckScript(detectContract, sb.String(), fns)
		if r.Valid || !hasIssueCode(r, "AST_NODE_LIMIT_EXCEEDED") {
			t.Fatalf("expected AST_NODE_LIMIT_EXCEEDED, got: %+v", r)
		}
	})
}
