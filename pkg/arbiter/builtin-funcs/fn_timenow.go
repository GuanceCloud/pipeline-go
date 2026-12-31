// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"
	"time"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/session"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

var timeNow = time.Now

func taskNow(ctx *runtimev2.Task) time.Time {
	if ctx != nil {
		if v, ok := ctx.PValue(PClock); ok && v != nil {
			if clk, ok := v.(execctx.Clock); ok && clk != nil {
				return clk.Now()
			}
		}
		if v, ok := ctx.PValue(PSession); ok && v != nil {
			if sess, ok := v.(*session.DecisionSession); ok && sess != nil {
				if ec := sess.Context(); ec != nil && ec.Clock != nil {
					return ec.Clock.Now()
				}
			}
		}
		if v, ok := ctx.PValue(PExecContext); ok && v != nil {
			if ec, ok := v.(*execctx.Context); ok && ec != nil && ec.Clock != nil {
				return ec.Clock.Now()
			}
		}
	}
	return timeNow()
}

func hasTaskProfileContext(ctx *runtimev2.Task) bool {
	if ctx == nil {
		return false
	}
	if v, ok := ctx.PValue(PSession); ok && v != nil {
		if sess, ok := v.(*session.DecisionSession); ok && sess != nil {
			return true
		}
	}
	if v, ok := ctx.PValue(PExecContext); ok && v != nil {
		if ec, ok := v.(*execctx.Context); ok && ec != nil {
			return true
		}
	}
	return false
}

func taskNowFromVM(v *vm.VM) time.Time {
	if v != nil {
		if pv, ok := v.PrivateV2(PClock); ok && pv != nil {
			if clk, ok := pv.(execctx.Clock); ok && clk != nil {
				return clk.Now()
			}
		}
		if pv, ok := v.PrivateV2(PSession); ok && pv != nil {
			if sess, ok := pv.(*session.DecisionSession); ok && sess != nil {
				if ec := sess.Context(); ec != nil && ec.Clock != nil {
					return ec.Clock.Now()
				}
			}
		}
		if pv, ok := v.PrivateV2(PExecContext); ok && pv != nil {
			if ec, ok := pv.(*execctx.Context); ok && ec != nil && ec.Clock != nil {
				return ec.Clock.Now()
			}
		}
	}
	return timeNow()
}

func hasVMProfileContext(v *vm.VM) bool {
	if v == nil {
		return false
	}
	if pv, ok := v.PrivateV2(PSession); ok && pv != nil {
		if sess, ok := pv.(*session.DecisionSession); ok && sess != nil {
			return true
		}
	}
	if pv, ok := v.PrivateV2(PExecContext); ok && pv != nil {
		if ec, ok := pv.(*execctx.Context); ok && ec != nil {
			return true
		}
	}
	return false
}

var FnTimeNowDesc = runtimev2.FnDesc{
	Name: "time_now",
	Desc: "Get the current timestamp with the specified precision.",
	Params: []*runtimev2.Param{
		{
			Name: "precision",
			Desc: "The precision of the timestamp. Supported values: `ns`, `us`, `ms`, `s`.",
			Typs: []ast.DType{ast.String},
			Val:  func() any { return "ns" },
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "Returns the current timestamp.",
			Typs: []ast.DType{ast.Int},
		},
	},
}

func FnTimeNowCheck(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, funcExpr, FnTimeNowDesc.Params)
}

func FnTimenow(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	precision, err := runtimev2.GetParamString(ctx, funcExpr, FnTimeNowDesc.Params, 0)
	if err != nil {
		return err
	}

	now := taskNow(ctx)
	var ts int64
	if hasTaskProfileContext(ctx) {
		var ok bool
		ts, ok = timestampWithPrecisionStrict(now, precision)
		if !ok {
			return safeRunError(ctx,
				fmt.Sprintf("invalid time_now precision %q (expected s|ms|us|ns)", precision),
				exprPos(funcExpr))
		}
	} else {
		ts = timestampWithPrecision(now, precision)
	}

	ctx.Regs.ReturnAppend(
		runtimev2.V{V: ts, T: ast.Int},
	)
	return nil
}

func currentTimestamp(precision string) int64 {
	return timestampWithPrecision(timeNow(), precision)
}

func timestampWithPrecisionStrict(now time.Time, precision string) (int64, bool) {
	switch precision {
	case "s":
		return now.Unix(), true
	case "ms":
		return now.UnixMilli(), true
	case "us":
		return now.UnixMicro(), true
	case "ns":
		return now.UnixNano(), true
	default:
		return 0, false
	}
}

func timestampWithPrecision(now time.Time, precision string) int64 {
	if ts, ok := timestampWithPrecisionStrict(now, precision); ok {
		return ts
	}
	return now.UnixNano()
}
