// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"errors"
	"fmt"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/session"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/state"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

var FnStateGetDesc = runtimev2.FnDesc{
	Name: "state_get",
	Desc: "Read a persistent state record from the current rule namespace.",
	Params: []*runtimev2.Param{
		{
			Name: "key",
			Desc: "State key to look up.",
			Typs: []ast.DType{ast.String},
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "State lookup result map containing exists, value, version, and expires_at_ms.",
			Typs: []ast.DType{ast.Map},
		},
	},
}

func FnStateGetCheck(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, expr, FnStateGetDesc.Params)
}

func FnStateGet(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	sess, plErr := getDecisionSession(ctx, expr)
	if plErr != nil {
		return plErr
	}

	key, plErr := runtimev2.GetParamString(ctx, expr, FnStateGetDesc.Params, 0)
	if plErr != nil {
		return plErr
	}

	rec, err := sess.StateGet(taskContext(ctx), key)
	if err != nil {
		if errors.Is(err, state.ErrKeyNotFound) {
			ctx.Regs.ReturnAppend(runtimev2.V{
				V: map[string]any{
					"exists":        false,
					"value":         nil,
					"version":       int64(0),
					"expires_at_ms": int64(0),
				},
				T: ast.Map,
			})
			return nil
		}
		return runtimev2.NewRunError(ctx, fmt.Sprintf("state_get failed: %v", err), expr.NamePos)
	}

	decoded, err := session.DecodeStateValue(rec)
	if err != nil {
		return runtimev2.NewRunError(ctx, fmt.Sprintf("state_get decode failed: %v", err), expr.NamePos)
	}

	ctx.Regs.ReturnAppend(runtimev2.V{
		V: map[string]any{
			"exists":        true,
			"value":         decoded,
			"version":       int64(rec.Version),
			"expires_at_ms": rec.ExpiresAtMS,
		},
		T: ast.Map,
	})
	return nil
}

var FnStatePutDesc = runtimev2.FnDesc{
	Name: "state_put",
	Desc: "Write or CAS-update a persistent state value in the current rule namespace.",
	Params: []*runtimev2.Param{
		{
			Name: "key",
			Desc: "State key to write.",
			Typs: []ast.DType{ast.String},
		},
		{
			Name: "value",
			Desc: "Value to store.",
			Typs: []ast.DType{ast.Int, ast.Float, ast.Bool, ast.String, ast.List, ast.Map},
		},
		{
			Name: "expected_version",
			Desc: "Optional CAS expected version. Negative values perform an unconditional write.",
			Typs: []ast.DType{ast.Int},
			Val:  func() any { return int64(-1) },
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "New version number of the stored record.",
			Typs: []ast.DType{ast.Int},
		},
	},
}

func FnStatePutCheck(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, expr, FnStatePutDesc.Params)
}

func FnStatePut(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	sess, plErr := getDecisionSession(ctx, expr)
	if plErr != nil {
		return plErr
	}

	key, plErr := runtimev2.GetParamString(ctx, expr, FnStatePutDesc.Params, 0)
	if plErr != nil {
		return plErr
	}

	val, plErr := runtimev2.GetParam(ctx, expr, FnStatePutDesc.Params, 1)
	if plErr != nil {
		return plErr
	}
	switch tv := val.(type) {
	case int:
		val = int64(tv)
	case int64, float64, bool, string, []any, map[string]any:
	case float32:
		val = float64(tv)
	default:
		return RunFnPTypErr(ctx, FnStatePutDesc.Params[1], expr.NamePos)
	}

	expectedVersion, plErr := runtimev2.GetParamInt(ctx, expr, FnStatePutDesc.Params, 2)
	if plErr != nil {
		return plErr
	}

	var expectedPtr *uint64
	if expectedVersion >= 0 {
		v := uint64(expectedVersion)
		expectedPtr = &v
	}

	ver, err := sess.StatePut(taskContext(ctx), key, val, expectedPtr)
	if err != nil {
		return runtimev2.NewRunError(ctx, fmt.Sprintf("state_put failed: %v", err), expr.NamePos)
	}

	ctx.Regs.ReturnAppend(runtimev2.V{V: int64(ver), T: ast.Int})
	return nil
}

var FnStateDelDesc = runtimev2.FnDesc{
	Name: "state_del",
	Desc: "Delete a persistent state key from the current rule namespace.",
	Params: []*runtimev2.Param{
		{
			Name: "key",
			Desc: "State key to delete.",
			Typs: []ast.DType{ast.String},
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "Returns true when the delete is staged.",
			Typs: []ast.DType{ast.Bool},
		},
	},
}

func FnStateDelCheck(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, expr, FnStateDelDesc.Params)
}

func FnStateDel(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	sess, plErr := getDecisionSession(ctx, expr)
	if plErr != nil {
		return plErr
	}

	key, plErr := runtimev2.GetParamString(ctx, expr, FnStateDelDesc.Params, 0)
	if plErr != nil {
		return plErr
	}

	if err := sess.StateDel(taskContext(ctx), key); err != nil {
		return runtimev2.NewRunError(ctx, fmt.Sprintf("state_del failed: %v", err), expr.NamePos)
	}

	ctx.Regs.ReturnAppend(runtimev2.V{V: true, T: ast.Bool})
	return nil
}
