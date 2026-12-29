// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package contract

import (
	"strings"
	"testing"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func headerStubFn(name string) *runtimev2.Fn {
	return &runtimev2.Fn{
		CallCheck: func(_ *runtimev2.Task, _ *ast.CallExpr) *errchain.PlError { return nil },
		Call:      func(_ *runtimev2.Task, _ *ast.CallExpr) *errchain.PlError { return nil },
		Desc:      runtimev2.FnDesc{Name: name},
	}
}

func TestExtractHeaderContract_ValidAndIndentationPreserved(t *testing.T) {
	script := `
# Copyright 2026 Guance Cloud
# Rule: UEBA sensitive access detection

# @arbiter-contract
# id: ueba_rule_01
# version: 2
# state_epoch: 3
# execution:
#   profile: detect
#   trigger: scheduled_incremental
#   interval: 15m
#   allowed_lateness: 5m
# state:
#   ttl: 90d
#   ttl_mode: sliding
#   max_keys: 5000
#   max_bytes: 8388608
# windows:
#   login_fail_1h:
#     type: sum
#     duration: 1h
#     resolution: 5m
# models:
#   user_behavior:
#     entity: user_id
#     fallback:
#       order: [department, global]
#       shrinkage_k: 20
#       exclude_current_entity: true
#     features:
#       bytes_out:
#         type: numeric_stats
#         min_samples: 20
#         clamp_sigma: 4.0
#       active_res:
#         type: rolling_distinct
#         duration: 1h
#         resolution: 5m
#         gate_behavior: window_only
#     gate:
#       max_anomaly_score: 0.75
#       cold_bypass: true
# drifts:
#   user_vs_dept:
#     model: user_behavior
#     left: current_entity
#     right: department_peer
#     features: [bytes_out]
#     min_samples: 10
# outputs:
#   signals:
#     exfil_alert:
#       cooldown: 1h
#       stage: 1
#       max_hops: 1
# @end-arbiter-contract

ctx = exec_context()
res = model_eval_update("user_behavior", {"bytes_out": 100})
d = model_drift("user_vs_dept")
cnt = win_sum("login_fail_1h")
if res["score"] >= 0.8 {
    signal_emit("exfil_alert", "high", {"cnt": cnt, "drift": d["score"]})
}
`

	c, found, err := ExtractHeaderContract(script)
	require.NoError(t, err)
	require.True(t, found)
	require.NotNil(t, c)

	assert.Equal(t, "ueba_rule_01", c.ID)
	assert.Equal(t, uint64(2), c.Version)
	assert.Equal(t, uint64(3), c.StateEpoch)
	assert.Equal(t, execctx.ProfileDetect, c.Execution.Profile)
	assert.Equal(t, "15m", c.Execution.Interval)
	assert.Equal(t, "90d", c.State.TTL)
	assert.Equal(t, "sliding", c.State.TTLMode)
	assert.Equal(t, 5000, c.State.MaxKeys)
	require.Contains(t, c.Windows, "login_fail_1h")
	require.Contains(t, c.Models, "user_behavior")
	require.NotNil(t, c.Models["user_behavior"].Fallback)
	assert.True(t, c.Models["user_behavior"].Fallback.ExcludeCurrentEntity)
	assert.Equal(t, []string{"department", "global"}, c.Models["user_behavior"].Fallback.Order)
	require.Contains(t, c.Models["user_behavior"].Features, "bytes_out")
	assert.Equal(t, "window_only", c.Models["user_behavior"].Features["active_res"].GateBehavior)
	require.Contains(t, c.Drifts, "user_vs_dept")
	require.Contains(t, c.Outputs.Signals, "exfil_alert")

	// Verify CheckScript and CheckScriptWithHeader work directly on the full script.
	allowed := map[string]*runtimev2.Fn{
		"exec_context":      headerStubFn("exec_context"),
		"model_eval_update": headerStubFn("model_eval_update"),
		"model_drift":       headerStubFn("model_drift"),
		"win_sum":           headerStubFn("win_sum"),
		"signal_emit":       headerStubFn("signal_emit"),
	}
	report := CheckScript(c, script, allowed)
	assert.True(t, report.Valid, "CheckScript should pass with header script: %+v", report.Issues)

	c2, report2, err := CheckScriptWithHeader(script, allowed)
	require.NoError(t, err)
	require.NotNil(t, c2)
	require.NotNil(t, report2)
	assert.Equal(t, c.Digest(), c2.Digest())
	assert.True(t, report2.Valid)
}

func TestExtractHeaderContract_FormattingVariations(t *testing.T) {
	t.Run("no_header_returns_nil_false_nil", func(t *testing.T) {
		script := "# regular comment\nx = 1\n"
		c, found, err := ExtractHeaderContract(script)
		require.NoError(t, err)
		assert.False(t, found)
		assert.Nil(t, c)

		c2, rep, err := CheckScriptWithHeader(script, nil)
		require.NoError(t, err)
		assert.Nil(t, c2)
		assert.Nil(t, rep)
	})

	t.Run("string_literal_mentioning_marker_not_treated_as_header", func(t *testing.T) {
		script := `msg = "# @arbiter-contract"` + "\n"
		c, found, err := ExtractHeaderContract(script)
		require.NoError(t, err)
		assert.False(t, found)
		assert.Nil(t, c)
	})

	t.Run("crlf_bom_empty_comment_lines_and_compact_hash", func(t *testing.T) {
		script := "\xef\xbb\xbf#@arbiter-contract\r\n" +
			"#id: crlf_rule\r\n" +
			"#\r\n" +
			"#version: 1\r\n" +
			"#execution:\r\n" +
			"#  profile: detect\r\n" +
			"#  # nested yaml comment\r\n" +
			"#  interval: 5m\r\n" +
			"#@end-arbiter-contract\r\n\r\n" +
			"x = 1\r\n"

		c, found, err := ExtractHeaderContract(script)
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, "crlf_rule", c.ID)
		assert.Equal(t, uint64(1), c.Version)
		assert.Equal(t, execctx.ProfileDetect, c.Execution.Profile)
		assert.Equal(t, "5m", c.Execution.Interval)
	})

	t.Run("indented_comment_block_preserves_relative_yaml_indent", func(t *testing.T) {
		script := "  # @arbiter-contract\n" +
			"  # id: indented_rule\n" +
			"  # execution:\n" +
			"  #   profile: judge\n" +
			"  # @end-arbiter-contract\n" +
			"x = 1\n"

		c, found, err := ExtractHeaderContract(script)
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, "indented_rule", c.ID)
		assert.Equal(t, execctx.ProfileJudge, c.Execution.Profile)
	})
}

func TestExtractHeaderContract_FailClosedErrors(t *testing.T) {
	cases := []struct {
		name    string
		script  string
		wantErr string
	}{
		{
			name: "unclosed_header_eof",
			script: `# @arbiter-contract
# id: unclosed
# execution:
#   profile: detect
`,
			wantErr: "unclosed @arbiter-contract header",
		},
		{
			name: "unclosed_header_followed_by_code",
			script: `# @arbiter-contract
# id: unclosed_code
# execution:
#   profile: detect
x = 1
`,
			wantErr: "unclosed",
		},
		{
			name: "non_comment_line_inside_header",
			script: `# @arbiter-contract
# id: bad_line
x = 1
# execution:
#   profile: detect
# @end-arbiter-contract
`,
			wantErr: "unexpected non-comment line",
		},
		{
			name: "stray_end_marker_without_start",
			script: `# just a comment
# @end-arbiter-contract
x = 1
`,
			wantErr: "without matching @arbiter-contract",
		},
		{
			name: "duplicate_headers",
			script: `# @arbiter-contract
# id: first
# execution:
#   profile: detect
# @end-arbiter-contract

x = 1

# @arbiter-contract
# id: second
# execution:
#   profile: detect
# @end-arbiter-contract
`,
			wantErr: "duplicate @arbiter-contract",
		},
		{
			name: "nested_start_marker",
			script: `# @arbiter-contract
# id: outer
# @arbiter-contract
# @end-arbiter-contract
`,
			wantErr: "duplicate @arbiter-contract",
		},
		{
			name: "header_after_executable_code",
			script: `x = 1
# @arbiter-contract
# id: late_header
# execution:
#   profile: detect
# @end-arbiter-contract
`,
			wantErr: "must appear at the top of the script",
		},
		{
			name: "empty_header",
			script: `# @arbiter-contract
#
# @end-arbiter-contract
x = 1
`,
			wantErr: "empty @arbiter-contract header",
		},
		{
			name: "trailing_tokens_on_start_marker",
			script: `# @arbiter-contract v2
# id: r1
# execution:
#   profile: detect
# @end-arbiter-contract
`,
			wantErr: "unexpected trailing content",
		},
		{
			name: "trailing_tokens_on_end_marker",
			script: `# @arbiter-contract
# id: r1
# execution:
#   profile: detect
# @end-arbiter-contract extra
`,
			wantErr: "unexpected trailing content",
		},
		{
			name: "invalid_yaml_syntax",
			script: `# @arbiter-contract
# id: [unclosed
# @end-arbiter-contract
`,
			wantErr: "invalid @arbiter-contract header YAML",
		},
		{
			name: "unknown_yaml_field_rejected_strictly",
			script: `# @arbiter-contract
# id: strict_fail
# execution:
#   profile: detect
# unknown_top_level_field: true
# @end-arbiter-contract
`,
			wantErr: "invalid @arbiter-contract header YAML",
		},
		{
			name: "contract_validation_failure_invalid_profile",
			script: `# @arbiter-contract
# id: bad_profile
# execution:
#   profile: bogus
# @end-arbiter-contract
`,
			wantErr: "INVALID_PROFILE",
		},
		{
			name: "contract_validation_failure_judge_mutable_state",
			script: `# @arbiter-contract
# id: bad_judge
# execution:
#   profile: judge
# state:
#   ttl: 7d
#   ttl_mode: sliding
# @end-arbiter-contract
`,
			wantErr: "JUDGE_STATE_WRITE_FORBIDDEN",
		},
		{
			name: "oversized_header_rejected",
			script: "# @arbiter-contract\n# id: big\n# execution:\n#   profile: detect\n" +
				strings.Repeat("# # "+strings.Repeat("a", 1000)+"\n", 300) +
				"# @end-arbiter-contract\n",
			wantErr: "exceeds maximum size",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, found, err := ExtractHeaderContract(tc.script)
			require.Error(t, err)
			assert.False(t, found)
			assert.Nil(t, c)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestCheckScriptWithHeader_DetectsUndeclaredReferences(t *testing.T) {
	script := `# @arbiter-contract
# id: ref_check
# version: 1
# execution:
#   profile: detect
# models:
#   declared_model:
#     entity: user_id
#     features:
#       x:
#         type: numeric_stats
# @end-arbiter-contract

res = model_eval("undeclared_model", {"x": 1})
`
	allowed := map[string]*runtimev2.Fn{
		"model_eval": headerStubFn("model_eval"),
	}
	c, report, err := CheckScriptWithHeader(script, allowed)
	require.NoError(t, err)
	require.NotNil(t, c)
	require.NotNil(t, report)
	assert.False(t, report.Valid)
	require.NotEmpty(t, report.Issues)
	assert.Equal(t, "UNKNOWN_MODEL_REF", report.Issues[0].Code)
}
