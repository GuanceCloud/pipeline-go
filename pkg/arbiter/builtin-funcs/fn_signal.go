// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

var FnSignalEmitDesc = runtimev2.FnDesc{
	Name: "signal_emit",
	Desc: "Emit a structured security signal buffered with atomic cooldown enforcement.",
	Params: []*runtimev2.Param{
		{
			Name: "signal_name",
			Desc: "Signal name declared in the rule contract.",
			Typs: []ast.DType{ast.String},
		},
		{
			Name: "severity",
			Desc: "Signal severity level (e.g. critical, high, medium, low, info).",
			Typs: []ast.DType{ast.String},
			Val:  func() any { return "medium" },
		},
		{
			Name: "payload",
			Desc: "Structured signal payload map.",
			Typs: []ast.DType{ast.Map},
			Val:  func() any { return map[string]any{} },
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "Emitted signal metadata map containing signal_id, output_id, signal_name, severity, and stage.",
			Typs: []ast.DType{ast.Map},
		},
	},
}

func FnSignalEmitCheck(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, expr, FnSignalEmitDesc.Params)
}

func FnSignalEmit(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	sess, plErr := getDecisionSession(ctx, expr)
	if plErr != nil {
		return plErr
	}

	signalName, plErr := runtimev2.GetParamString(ctx, expr, FnSignalEmitDesc.Params, 0)
	if plErr != nil {
		return plErr
	}

	severity, plErr := runtimev2.GetParamString(ctx, expr, FnSignalEmitDesc.Params, 1)
	if plErr != nil {
		return plErr
	}

	payload, plErr := runtimev2.GetParamMap(ctx, expr, FnSignalEmitDesc.Params, 2)
	if plErr != nil {
		return plErr
	}

	rec, err := sess.EmitSignal(taskContext(ctx), signalName, severity, payload)
	if err != nil {
		return runtimev2.NewRunError(ctx, fmt.Sprintf("signal_emit failed: %v", err), expr.NamePos)
	}

	ctx.Regs.ReturnAppend(runtimev2.V{
		V: map[string]any{
			"signal_id":   rec.SignalID,
			"output_id":   rec.OutputID,
			"signal_name": rec.SignalName,
			"severity":    rec.Severity,
			"stage":       int64(rec.Stage),
		},
		T: ast.Map,
	})
	return nil
}
