// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package platypus_test

import (
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/lang"
	"github.com/GuanceCloud/pipeline-go/lang/platypus"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/pipeline-go/ptinput/funcs"
	"github.com/GuanceCloud/platypus/pkg/ast"
	plruntime "github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWave1FnNamedArgsAndDefaultsPipeline(t *testing.T) {
	ts := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	t.Run("direct_tier1_and_tier2_create_point", func(t *testing.T) {
		src := `
fn score(base int, mul int = 2, bonus int = 1) -> int {
    return base * mul + bonus
}

fn label(prefix str, env str = "prod", suffix str = "ok") -> str {
    return prefix + ":" + env + ":" + suffix
}

fn classify(ms int, warn_ms int = 200, crit_ms int = 500) -> (str, int) {
    if ms >= crit_ms {
        return "critical", 3
    } elif ms >= warn_ms {
        return "warn", 2
    }
    return "ok", 1
}

# Direct reordered named args + skipped middle defaults + multi-return
s1 = score(bonus=7, base=10)
s2 = score(5, bonus=3)
l1 = label(suffix="v2", prefix="api")
tier, code = classify(crit_ms=400, ms=450)

# Inside Tier-1 builtins
add_key(s1, s1)
add_key(s2, s2)
add_key(l1, l1)
add_key(tier, tier)
add_key(code, code)
add_key(direct_t1, score(bonus=9, base=4))

# Inside Tier-2 legacy Pipeline builtin (create_point) -> exercises bridge resolveBridgedUserFnArgs
create_point(
    name=label(suffix="cpu", prefix="host"),
    tags={"env": label(prefix="t")},
    fields={"v": score(bonus=5, base=20), "lbl": label(suffix="sub", prefix="m")},
    category="L"
)
`
		scripts, errs := platypus.NewScripts(
			map[string]string{"named.p": src},
			lang.WithCat(point.Logging),
			lang.WithBackend(lang.BackendVM),
			lang.WithLanguageABI(parser.LanguageABIWave1),
		)
		require.Empty(t, errs)
		sc := scripts["named.p"]
		require.NotNil(t, sc)
		defer sc.Cleanup()

		// 1. Single-point Run
		pt := point.NewPoint("orig", point.NewKVs(map[string]any{"message": "hello"}), point.WithTime(ts))
		plpt := ptinput.PtWrap(point.Logging, pt)
		require.NoError(t, sc.Run(plpt, nil, nil))

		assert.Equal(t, int64(27), pt.Get("s1"))
		assert.Equal(t, int64(13), pt.Get("s2"))
		assert.Equal(t, "api:prod:v2", pt.Get("l1"))
		assert.Equal(t, "critical", pt.Get("tier"))
		assert.Equal(t, int64(3), pt.Get("code"))
		assert.Equal(t, int64(17), pt.Get("direct_t1"))

		subs := plpt.GetSubPoint()
		require.Len(t, subs, 1)
		assert.Equal(t, "host:prod:cpu", subs[0].GetPtName())
		assert.Equal(t, "t:prod:ok", subs[0].Tags()["env"])
		assert.Equal(t, int64(45), subs[0].Fields()["v"])
		assert.Equal(t, "m:prod:sub", subs[0].Fields()["lbl"])

		// 2. Batch RunBatch
		bpt := point.NewPoint("orig", point.NewKVs(map[string]any{"message": "batch"}), point.WithTime(ts))
		batchRes := sc.RunBatch([]*point.Point{bpt}, nil, nil)
		assert.Equal(t, 1, batchRes.Processed)
		assert.Equal(t, 0, batchRes.Errors)
		assert.Equal(t, int64(27), bpt.Get("s1"))
		assert.Equal(t, "api:prod:v2", bpt.Get("l1"))
		require.Len(t, batchRes.SubPlPts, 1)
		assert.Equal(t, "host:prod:cpu", batchRes.SubPlPts[0].GetPtName())
		assert.Equal(t, int64(45), batchRes.SubPlPts[0].Fields()["v"])
	})

	t.Run("inside_custom_tier2_legacy_builtin", func(t *testing.T) {
		callMap := maps.Clone(funcs.FuncsMap)
		checkMap := maps.Clone(funcs.FuncsCheckMap)
		callMap["custom_tier2_record"] = func(ctx *plruntime.Task, expr *ast.CallExpr) *errchain.PlError {
			if len(expr.Param) != 2 {
				return plruntime.NewRunError(ctx, "expected 2 args", expr.NamePos)
			}
			kVal, _, err := plruntime.RunStmt(ctx, expr.Param[0])
			if err != nil {
				return err
			}
			vVal, vDT, err := plruntime.RunStmt(ctx, expr.Param[1])
			if err != nil {
				return err
			}
			if ptIn, ok := ctx.InData().(ptinput.PlInputPt); ok {
				ptIn.Set(kVal.(string), vVal, vDT)
			}
			return nil
		}
		checkMap["custom_tier2_record"] = func(_ *plruntime.Task, _ *ast.CallExpr) *errchain.PlError {
			return nil
		}

		src := `
fn calc(a int, scale int = 3, offset int = 2) -> int {
    return a * scale + offset
}

# Call Wave 1 fn with reordered named args & default inside a custom Tier-2 RawInvoke builtin
custom_tier2_record("bridged_res", calc(offset=10, a=7))
`
		scripts, errs := platypus.NewScripts(
			map[string]string{"custom_t2.p": src},
			lang.WithCat(point.Logging),
			lang.WithBackend(lang.BackendVM),
			lang.WithLanguageABI(parser.LanguageABIWave1),
			lang.WithFn(callMap, checkMap),
		)
		require.Empty(t, errs)
		sc := scripts["custom_t2.p"]
		defer sc.Cleanup()

		pt := point.NewPoint("m", point.NewKVs(map[string]any{"message": "x"}), point.WithTime(ts))
		plpt := ptinput.PtWrap(point.Logging, pt)
		require.NoError(t, sc.Run(plpt, nil, nil))
		assert.Equal(t, int64(31), pt.Get("bridged_res"))
	})
}

func TestPlErrorUnwrapFuelExhaustedPipeline(t *testing.T) {
	ts := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	t.Run("top_level_loop_preserves_err_fuel_exhausted_unwrap", func(t *testing.T) {
		src := `
s = 0
for i = 0; i < 10000; i += 1 {
    s += i
}
add_key(s, s)
`
		scripts, errs := platypus.NewScripts(
			map[string]string{"fuel_unwrap.p": src},
			lang.WithCat(point.Logging),
			lang.WithBackend(lang.BackendVM),
		)
		require.Empty(t, errs)
		sc := scripts["fuel_unwrap.p"]
		defer sc.Cleanup()

		pt := point.NewPoint("m", point.NewKVs(map[string]any{"message": "x"}), point.WithTime(ts))
		plpt := ptinput.PtWrap(point.Logging, pt)
		pv := ptinput.AcquirePointView()
		defer ptinput.ReleasePointView(pv)
		pv.BindPt(plpt, sc.FieldSchema())

		v := vm.Acquire()
		defer vm.Release(v)
		err := v.Execute(sc.VMProgram(), vm.ExecOptions{
			Input:         pv,
			SlotInput:     pv.SlotInput(),
			HostPoint:     pv,
			Fuel:          50,
			LegacyV1Funcs: funcs.DefaultPipelineLegacyV1Dispatch(),
		})
		require.Error(t, err)
		var plErr *errchain.PlError
		require.ErrorAs(t, err, &plErr)
		assert.ErrorIs(t, err, vm.ErrFuelExhausted)
		assert.ErrorIs(t, plErr.Unwrap(), vm.ErrFuelExhausted)
	})

	t.Run("inside_tier2_bridged_user_fn_preserves_err_fuel_exhausted_unwrap", func(t *testing.T) {
		src := `
fn spin(limit int, step int = 1) -> str {
    acc = 0
    i = 0
    while i < limit {
        acc += step
        i += 1
    }
    return "done"
}

create_point(
    name=spin(step=2, limit=10000),
    tags={"k": "v"},
    fields={"x": 1}
)
`
		scripts, errs := platypus.NewScripts(
			map[string]string{"fuel_bridge.p": src},
			lang.WithCat(point.Logging),
			lang.WithBackend(lang.BackendVM),
			lang.WithLanguageABI(parser.LanguageABIWave1),
		)
		require.Empty(t, errs)
		sc := scripts["fuel_bridge.p"]
		defer sc.Cleanup()

		pt := point.NewPoint("m", point.NewKVs(map[string]any{"message": "x"}), point.WithTime(ts))
		plpt := ptinput.PtWrap(point.Logging, pt)
		pv := ptinput.AcquirePointView()
		defer ptinput.ReleasePointView(pv)
		pv.BindPt(plpt, sc.FieldSchema())

		v := vm.Acquire()
		defer vm.Release(v)
		err := v.Execute(sc.VMProgram(), vm.ExecOptions{
			Input:         pv,
			SlotInput:     pv.SlotInput(),
			HostPoint:     pv,
			Fuel:          60,
			LegacyV1Funcs: funcs.DefaultPipelineLegacyV1Dispatch(),
		})
		require.Error(t, err)
		var plErr *errchain.PlError
		require.ErrorAs(t, err, &plErr)
		assert.True(t, errors.Is(err, vm.ErrFuelExhausted), "expected errors.Is(err, vm.ErrFuelExhausted), got: %v", err)
		assert.ErrorIs(t, plErr.Unwrap(), vm.ErrFuelExhausted)
	})
}
