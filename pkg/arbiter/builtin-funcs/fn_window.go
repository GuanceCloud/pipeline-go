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

var FnWinSumDesc = runtimev2.FnDesc{
	Name: "win_sum",
	Desc: "Read or increment a bounded sliding sum window view declared in the rule contract.",
	Params: []*runtimev2.Param{
		{
			Name: "view_name",
			Desc: "Declared sum window view name.",
			Typs: []ast.DType{ast.String},
		},
		{
			Name: "entity_key",
			Desc: "Optional entity key override. Defaults to the contract group_by field or execution entity_id.",
			Typs: []ast.DType{ast.String},
			Val:  func() any { return "" },
		},
		{
			Name: "delta",
			Desc: "Optional numeric increment to add. Leave 0 to query without mutating.",
			Typs: []ast.DType{ast.Float, ast.Int},
			Val:  func() any { return 0.0 },
		},
		{
			Name: "event_id",
			Desc: "Optional deduplication event ID. Defaults to the execution context event_id.",
			Typs: []ast.DType{ast.String},
			Val:  func() any { return "" },
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "Current sliding window sum.",
			Typs: []ast.DType{ast.Float},
		},
	},
}

func FnWinSumCheck(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, expr, FnWinSumDesc.Params)
}

func FnWinSum(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	sess, plErr := getDecisionSession(ctx, expr)
	if plErr != nil {
		return plErr
	}

	viewName, plErr := runtimev2.GetParamString(ctx, expr, FnWinSumDesc.Params, 0)
	if plErr != nil {
		return plErr
	}

	entityKey, plErr := runtimev2.GetParamString(ctx, expr, FnWinSumDesc.Params, 1)
	if plErr != nil {
		return plErr
	}

	deltaRaw, plErr := runtimev2.GetParam(ctx, expr, FnWinSumDesc.Params, 2)
	if plErr != nil {
		return plErr
	}
	var delta float64
	switch v := deltaRaw.(type) {
	case float64:
		delta = v
	case float32:
		delta = float64(v)
	case int64:
		delta = float64(v)
	case int:
		delta = float64(v)
	default:
		return RunFnPTypErr(ctx, FnWinSumDesc.Params[2], expr.NamePos)
	}

	eventID, plErr := runtimev2.GetParamString(ctx, expr, FnWinSumDesc.Params, 3)
	if plErr != nil {
		return plErr
	}

	sum, err := sess.WinSum(taskContext(ctx), viewName, entityKey, delta, eventID)
	if err != nil {
		return runtimev2.NewRunError(ctx, fmt.Sprintf("win_sum failed: %v", err), expr.NamePos)
	}

	ctx.Regs.ReturnAppend(runtimev2.V{V: sum, T: ast.Float})
	return nil
}

var FnWinUniqDesc = runtimev2.FnDesc{
	Name: "win_uniq",
	Desc: "Read or add a member into a bounded exact distinct window view declared in the rule contract.",
	Params: []*runtimev2.Param{
		{
			Name: "view_name",
			Desc: "Declared exact_distinct window view name.",
			Typs: []ast.DType{ast.String},
		},
		{
			Name: "entity_key",
			Desc: "Optional entity key override. Defaults to the contract group_by field or execution entity_id.",
			Typs: []ast.DType{ast.String},
			Val:  func() any { return "" },
		},
		{
			Name: "member",
			Desc: "Optional member value to add. Leave empty to query without mutating.",
			Typs: []ast.DType{ast.String},
			Val:  func() any { return "" },
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "Current exact distinct count within the sliding window.",
			Typs: []ast.DType{ast.Int},
		},
	},
}

func FnWinUniqCheck(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, expr, FnWinUniqDesc.Params)
}

func FnWinUniq(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	sess, plErr := getDecisionSession(ctx, expr)
	if plErr != nil {
		return plErr
	}

	viewName, plErr := runtimev2.GetParamString(ctx, expr, FnWinUniqDesc.Params, 0)
	if plErr != nil {
		return plErr
	}

	entityKey, plErr := runtimev2.GetParamString(ctx, expr, FnWinUniqDesc.Params, 1)
	if plErr != nil {
		return plErr
	}

	member, plErr := runtimev2.GetParamString(ctx, expr, FnWinUniqDesc.Params, 2)
	if plErr != nil {
		return plErr
	}

	cnt, err := sess.WinUniq(taskContext(ctx), viewName, entityKey, member)
	if err != nil {
		return runtimev2.NewRunError(ctx, fmt.Sprintf("win_uniq failed: %v", err), expr.NamePos)
	}

	ctx.Regs.ReturnAppend(runtimev2.V{V: cnt, T: ast.Int})
	return nil
}
