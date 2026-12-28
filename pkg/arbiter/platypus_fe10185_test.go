// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package arbiter

import (
	"bytes"
	"errors"
	"maps"
	"testing"

	funcs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/opt"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/script"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/trigger"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWave1FnNamedArgsAndDefaultsArbiter(t *testing.T) {
	t.Run("direct_tier1_and_tier2_setopt", func(t *testing.T) {
		src := `
fn calc_keepalive(base int, mul int = 2, bonus int = 5) -> int {
    return base * mul + bonus
}

fn summarize(service str, env str = "prod", sev str = "warn") -> (str, str) {
    return strfmt("%s:%s:%s", service, env, sev), sev
}

# Reordered named args + skipped middle default + multi-return
msg, level = summarize(sev="high", service="auth-api")

# Standard Tier-2 legacy Arbiter builtin (setopt) via PlanCalls bridgeHelper
setopt(trigger_keepalive=calc_keepalive(bonus=15, base=30))

# Tier-1 Arbiter builtins (printf + trigger) with Wave 1 named-arg calls
printf("%s|%d\n", msg, calc_keepalive(10, bonus=4))
trigger(
    result=calc_keepalive(bonus=7, base=12),
    status=level,
    dimension_tags={"summary": msg},
    related_data={"keepalive_default": calc_keepalive(base=20)}
)
`
		var out bytes.Buffer
		tr := trigger.NewTr()
		o := opt.NewOption()

		compiled, err := Compile("wave1_named.p", src, WithEngineVM(), WithWave1())
		require.NoError(t, err)
		require.NoError(t, compiled.Run(WithStdout(&out), WithTrigger(tr), WithOptions(o)))

		assert.Equal(t, 75, o.GetTriggerKeepalive())
		assert.Equal(t, "auth-api:prod:high|24\n", out.String())
		res := tr.Result()
		require.Len(t, res, 1)
		assert.Equal(t, int64(31), res[0].Result)
		assert.Equal(t, "high", res[0].Status)
		assert.Equal(t, "auth-api:prod:high", res[0].DimensionTags["summary"])
		assert.Equal(t, int64(45), res[0].RelatedData["keepalive_default"])
	})

	t.Run("inside_custom_tier2_legacy_v2_builtin", func(t *testing.T) {
		customFns := maps.Clone(funcs.Funcs)
		customFns["custom_t2_echo"] = &runtimev2.Fn{
			Desc: runtimev2.FnDesc{
				Name: "custom_t2_echo",
				Params: []*runtimev2.Param{
					{Name: "val", Typs: []ast.DType{ast.Int, ast.String}},
				},
				Returns: []*runtimev2.Param{
					{Typs: []ast.DType{ast.Int, ast.String}},
				},
			},
			CallCheck: func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
				return runtimev2.CheckPassParam(ctx, expr, []*runtimev2.Param{
					{Name: "val", Typs: []ast.DType{ast.Int, ast.String}},
				})
			},
			Call: func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
				raw, err := runtimev2.GetParam(ctx, expr, []*runtimev2.Param{
					{Name: "val", Typs: []ast.DType{ast.Int, ast.String}},
				}, 0)
				if err != nil {
					return err
				}
				val, dt := ast.DectDataType(raw)
				ctx.Regs.ReturnAppend(runtimev2.V{V: val, T: dt})
				return nil
			},
		}

		src := `
fn compute(a int, factor int = 4, delta int = 1) -> int {
    return a * factor + delta
}

# Custom Tier-2 builtin bypasses PlanCalls bridgeHelper and hits VM bridge
# makeUserFnToV2Adapter -> resolveBridgedUserFnArgs directly.
r1 = custom_t2_echo(val=compute(delta=9, a=6))
r2 = custom_t2_echo(compute(a=5))
printf("%d,%d", r1, r2)
`
		var out bytes.Buffer
		require.NoError(t, Run(
			"custom_t2_named.p",
			src,
			WithEngineVM(),
			WithWave1(),
			WithFuncs(customFns),
			WithStdout(&out),
		))
		assert.Equal(t, "33,21", out.String())
	})
}

func TestPlErrorUnwrapFuelExhaustedArbiter(t *testing.T) {
	t.Run("top_level_loop_preserves_err_fuel_exhausted_unwrap", func(t *testing.T) {
		sc, err := script.Compile("arb_fuel.p", `
s = 0
while s < 10000 {
    s += 1
}
`, funcs.Funcs, script.Options{LanguageABI: parser.LanguageABIWave1})
		require.NoError(t, err)
		require.NotNil(t, sc.Program)

		runErr := vm.Run(sc.Program, vm.ExecOptions{Fuel: 50})
		require.Error(t, runErr)
		var plErr *errchain.PlError
		require.ErrorAs(t, runErr, &plErr)
		assert.ErrorIs(t, runErr, vm.ErrFuelExhausted)
		assert.ErrorIs(t, plErr.Unwrap(), vm.ErrFuelExhausted)
	})

	t.Run("inside_custom_tier2_bridged_user_fn_preserves_err_fuel_exhausted_unwrap", func(t *testing.T) {
		customFns := maps.Clone(funcs.Funcs)
		customFns["custom_t2_eval"] = &runtimev2.Fn{
			Desc: runtimev2.FnDesc{
				Name:   "custom_t2_eval",
				Params: []*runtimev2.Param{{Name: "v", Typs: []ast.DType{ast.Int}}},
			},
			CallCheck: func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
				return runtimev2.CheckPassParam(ctx, expr, []*runtimev2.Param{{Name: "v", Typs: []ast.DType{ast.Int}}})
			},
			Call: func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
				_, err := runtimev2.GetParam(ctx, expr, []*runtimev2.Param{{Name: "v", Typs: []ast.DType{ast.Int}}}, 0)
				return err
			},
		}

		src := `
fn burn(n int, step int = 1) -> int {
    i = 0
    while i < n {
        i += step
    }
    return i
}
custom_t2_eval(v=burn(step=1, n=10000))
`
		sc, err := script.Compile("arb_fuel_bridge.p", src, customFns, script.Options{LanguageABI: parser.LanguageABIWave1})
		require.NoError(t, err)
		require.NotNil(t, sc.Program)

		runErr := vm.Run(sc.Program, vm.ExecOptions{Fuel: 50})
		require.Error(t, runErr)
		var plErr *errchain.PlError
		require.ErrorAs(t, runErr, &plErr)
		assert.True(t, errors.Is(runErr, vm.ErrFuelExhausted), "expected errors.Is(runErr, vm.ErrFuelExhausted), got: %v", runErr)
		assert.ErrorIs(t, plErr.Unwrap(), vm.ErrFuelExhausted)
	})
}
