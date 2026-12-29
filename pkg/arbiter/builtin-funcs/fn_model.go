// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/session"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

var FnModelEvalDesc = runtimev2.FnDesc{
	Name: "model_eval",
	Desc: "Evaluate a declared behavioral baseline model in read-only mode.",
	Params: []*runtimev2.Param{
		{
			Name: "model_name",
			Desc: "Declared model name from the rule contract.",
			Typs: []ast.DType{ast.String},
		},
		{
			Name: "obs",
			Desc: "Observation feature map to score against the model.",
			Typs: []ast.DType{ast.Map},
		},
		{
			Name: "entity_key",
			Desc: "Optional entity key override. Defaults to the execution context entity_id.",
			Typs: []ast.DType{ast.String},
			Val:  func() any { return "" },
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "Model evaluation result map containing score, status, severity, reasons, and per-feature breakdown.",
			Typs: []ast.DType{ast.Map},
		},
	},
}

func FnModelEvalCheck(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, expr, FnModelEvalDesc.Params)
}

func FnModelEval(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	sess, plErr := getDecisionSession(ctx, expr)
	if plErr != nil {
		return plErr
	}

	modelName, plErr := runtimev2.GetParamString(ctx, expr, FnModelEvalDesc.Params, 0)
	if plErr != nil {
		return plErr
	}

	obs, plErr := runtimev2.GetParamMap(ctx, expr, FnModelEvalDesc.Params, 1)
	if plErr != nil {
		return plErr
	}

	entityKey, plErr := runtimev2.GetParamString(ctx, expr, FnModelEvalDesc.Params, 2)
	if plErr != nil {
		return plErr
	}

	res, err := sess.ModelEval(taskContext(ctx), modelName, obs, entityKey)
	if err != nil {
		return runtimev2.NewRunError(ctx, fmt.Sprintf("model_eval failed: %v", err), expr.NamePos)
	}

	ctx.Regs.ReturnAppend(runtimev2.V{V: session.EvalResultToMap(res), T: ast.Map})
	return nil
}

var FnModelEvalUpdateDesc = runtimev2.FnDesc{
	Name: "model_eval_update",
	Desc: "Evaluate a declared behavioral baseline model and apply the fail-closed update gate.",
	Params: []*runtimev2.Param{
		{
			Name: "model_name",
			Desc: "Declared model name from the rule contract.",
			Typs: []ast.DType{ast.String},
		},
		{
			Name: "obs",
			Desc: "Observation feature map to score and conditionally learn.",
			Typs: []ast.DType{ast.Map},
		},
		{
			Name: "entity_key",
			Desc: "Optional entity key override. Defaults to the execution context entity_id.",
			Typs: []ast.DType{ast.String},
			Val:  func() any { return "" },
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "Model evaluation and update result map.",
			Typs: []ast.DType{ast.Map},
		},
	},
}

func FnModelEvalUpdateCheck(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, expr, FnModelEvalUpdateDesc.Params)
}

func FnModelEvalUpdate(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	sess, plErr := getDecisionSession(ctx, expr)
	if plErr != nil {
		return plErr
	}

	modelName, plErr := runtimev2.GetParamString(ctx, expr, FnModelEvalUpdateDesc.Params, 0)
	if plErr != nil {
		return plErr
	}

	obs, plErr := runtimev2.GetParamMap(ctx, expr, FnModelEvalUpdateDesc.Params, 1)
	if plErr != nil {
		return plErr
	}

	entityKey, plErr := runtimev2.GetParamString(ctx, expr, FnModelEvalUpdateDesc.Params, 2)
	if plErr != nil {
		return plErr
	}

	res, err := sess.ModelEvalUpdate(taskContext(ctx), modelName, obs, entityKey)
	if err != nil {
		return runtimev2.NewRunError(ctx, fmt.Sprintf("model_eval_update failed: %v", err), expr.NamePos)
	}

	ctx.Regs.ReturnAppend(runtimev2.V{V: session.EvalResultToMap(res), T: ast.Map})
	return nil
}

var FnModelDriftDesc = runtimev2.FnDesc{
	Name: "model_drift",
	Desc: "Compute distribution drift (PSI, JSD, Wasserstein-1) for a declared drift comparison.",
	Params: []*runtimev2.Param{
		{
			Name: "drift_name",
			Desc: "Declared drift specification name from the rule contract.",
			Typs: []ast.DType{ast.String},
		},
		{
			Name: "left_entity",
			Desc: "Optional left entity or peer key override.",
			Typs: []ast.DType{ast.String},
			Val:  func() any { return "" },
		},
		{
			Name: "right_entity",
			Desc: "Optional right entity or peer key override.",
			Typs: []ast.DType{ast.String},
			Val:  func() any { return "" },
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "Distribution drift result map containing status, drift_status, score, and per-feature metrics.",
			Typs: []ast.DType{ast.Map},
		},
	},
}

func FnModelDriftCheck(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, expr, FnModelDriftDesc.Params)
}

func FnModelDrift(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	sess, plErr := getDecisionSession(ctx, expr)
	if plErr != nil {
		return plErr
	}

	driftName, plErr := runtimev2.GetParamString(ctx, expr, FnModelDriftDesc.Params, 0)
	if plErr != nil {
		return plErr
	}

	leftEntity, plErr := runtimev2.GetParamString(ctx, expr, FnModelDriftDesc.Params, 1)
	if plErr != nil {
		return plErr
	}

	rightEntity, plErr := runtimev2.GetParamString(ctx, expr, FnModelDriftDesc.Params, 2)
	if plErr != nil {
		return plErr
	}

	res, err := sess.ModelDrift(taskContext(ctx), driftName, leftEntity, rightEntity)
	if err != nil {
		return runtimev2.NewRunError(ctx, fmt.Sprintf("model_drift failed: %v", err), expr.NamePos)
	}

	ctx.Regs.ReturnAppend(runtimev2.V{V: session.DriftResultToMap(res), T: ast.Map})
	return nil
}
