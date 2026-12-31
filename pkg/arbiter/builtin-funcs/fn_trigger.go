package funcs

import (
	"fmt"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/opt"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/session"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/trigger"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

var FnTriggerDesc = runtimev2.FnDesc{
	Name: "trigger",
	Desc: "Trigger a security event.",
	Params: []*runtimev2.Param{
		{
			Name: "result",
			Desc: "Event check result.",
			Typs: []ast.DType{ast.Int, ast.Float, ast.Bool, ast.String},
		},
		{
			Name: "status",
			Desc: "Event status. One of: (`critical`, `high`, `medium`, `low`, `info`).",
			Typs: []ast.DType{ast.String},
			Val: func() any {
				return ""
			},
		},
		{
			Name: "dimension_tags",
			Desc: "Dimension tags.",
			Typs: []ast.DType{ast.Map},
			Val: func() any {
				return map[string]any{}
			},
		},
		{
			Name: "related_data",
			Desc: "Related data.",
			Typs: []ast.DType{ast.Map},
			Val: func() any {
				return map[string]any{}
			},
		},
		{
			Name: "check_workspace_uuid",
			Desc: "UUID of the workspace related to the detection result.",
			Typs: []ast.DType{ast.String},
			Val: func() any {
				return ""
			},
		},
	},
}

func FnTriggerCheck(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, expr, FnTriggerDesc.Params)
}

func FnTrigger(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	result, err := runtimev2.GetParam(ctx, expr, FnTriggerDesc.Params, 0)
	if err != nil {
		return err
	}
	switch result.(type) {
	case int, int64, float64, bool, string:
	default:
		return runtimev2.NewRunError(ctx, "param result with unsupported value type", expr.NamePos)
	}

	status, err := runtimev2.GetParamString(ctx, expr, FnTriggerDesc.Params, 1)
	if err != nil {
		return err
	}
	dimTags, err := runtimev2.GetParamMap(ctx, expr, FnTriggerDesc.Params, 2)
	if err != nil {
		return err
	}
	if vErr := validateContainer("trigger dimension_tags", dimTags, maxFmtOutputBytes, 0); vErr != nil {
		return runtimev2.NewRunError(ctx, vErr.Error(), expr.NamePos)
	}
	relatedData, err := runtimev2.GetParamMap(ctx, expr, FnTriggerDesc.Params, 3)
	if err != nil {
		return err
	}
	if vErr := validateContainer("trigger related_data", relatedData, maxFmtOutputBytes, 0); vErr != nil {
		return runtimev2.NewRunError(ctx, vErr.Error(), expr.NamePos)
	}
	checkWorkspaceUUID, err := runtimev2.GetParamString(ctx, expr, FnTriggerDesc.Params, 4)
	if err != nil {
		return err
	}

	action, hasCtx, seErr := checkSideEffect(ctx, expr, sideEffectTrigger, status, map[string]any{
		"result":               result,
		"status":               status,
		"dimension_tags":       dimTags,
		"related_data":         relatedData,
		"check_workspace_uuid": checkWorkspaceUUID,
	})
	if seErr != nil {
		return seErr
	}
	if action == execctx.SideEffectRecord {
		return nil
	}

	if v, ok := ctx.PValue(PSession); ok && v != nil {
		if sess, ok := v.(*session.DecisionSession); ok && sess != nil && sess.Profile() != execctx.ProfileLegacy {
			var keepaliveSec int64
			if optVal, ok := ctx.PValue(POptions); ok && optVal != nil {
				if o, ok := optVal.(*opt.Option); ok && o != nil && o.GetTriggerKeepalive() > 0 {
					keepaliveSec = int64(o.GetTriggerKeepalive())
				}
			}
			if _, trigErr := sess.StageTriggerWithKeepalive(taskContext(ctx), result, status, dimTags, relatedData, checkWorkspaceUUID, keepaliveSec); trigErr != nil {
				return safeRunError(ctx, fmt.Sprintf("trigger failed: %v", trigErr), exprPos(expr))
			}
			return nil
		}
	}

	var tr *trigger.Trigger
	if v, ok := ctx.PValue(PTrigger); !ok {
		return nil
	} else if tv, ok := v.(*trigger.Trigger); ok {
		tr = tv
	}
	if tr == nil {
		return nil
	}

	if hasCtx {
		if trigErr := tr.TriggerChecked(result, status, dimTags, relatedData, checkWorkspaceUUID); trigErr != nil {
			return safeRunError(ctx, fmt.Sprintf("trigger failed: %v", trigErr), exprPos(expr))
		}
		return nil
	}
	tr.Trigger(result, status, dimTags, relatedData, checkWorkspaceUUID)
	return nil
}
