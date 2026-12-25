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
	"github.com/tidwall/gjson"
)

func gjsonGetBounded(jsonStr, jpath string) (gjson.Result, bool, error) {
	if len(jsonStr) > maxJSONInputBytes {
		return gjson.Result{}, false, fmt.Errorf("gjson input exceeds max size %d bytes", maxJSONInputBytes)
	}
	res := gjson.Get(jsonStr, jpath)
	if !res.Exists() || !gjson.Valid(jsonStr) {
		return gjson.Result{}, false, nil
	}
	if res.Type == gjson.JSON {
		if len(res.Raw) > maxJSONInputBytes {
			return gjson.Result{}, false, fmt.Errorf("gjson result exceeds max size %d bytes", maxJSONInputBytes)
		}
		if jsonExceedsDepth(res.Raw, maxJSONNestingDepth) {
			return gjson.Result{}, false, nil
		}
	}
	return res, true, nil
}

var FnGJSONDesc = runtimev2.FnDesc{
	Name: "gjson",
	Desc: "GJSON provides a fast and easy way to get values from a JSON document.",
	Params: []*runtimev2.Param{
		{
			Name: "input",
			Desc: "JSON format string to parse.",
			Typs: []ast.DType{ast.String},
		},
		{
			Name: "json_path",
			Desc: "JSON path.",
			Typs: []ast.DType{ast.String},
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "Parsed result.",
			Typs: ast.AllTyp(),
		},
		{
			Desc: "Parsed status.",
			Typs: []ast.DType{ast.Bool},
		},
	},
}

func FnGJSONCheck(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, funcExpr, FnGJSONDesc.Params)
}

func FnGJSON(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	jsonStr, err := runtimev2.GetParamString(ctx, funcExpr, FnGJSONDesc.Params, 0)
	if err != nil {
		return err
	}

	jpath, err := runtimev2.GetParamString(ctx, funcExpr, FnGJSONDesc.Params, 1)
	if err != nil {
		return err
	}

	res, ok, capErr := gjsonGetBounded(jsonStr, jpath)
	if capErr != nil {
		return runtimev2.NewRunError(ctx, capErr.Error(), funcExpr.NamePos)
	}
	if !ok {
		ctx.Regs.ReturnAppend(runtimev2.V{T: ast.Nil}, runtimev2.V{V: false, T: ast.Bool})
		return nil
	}

	var v runtimev2.V
	switch res.Type {
	case gjson.Number:
		v.V = res.Float()
		v.T = ast.Float
	case gjson.True, gjson.False:
		v.V = res.Bool()
		v.T = ast.Bool
	case gjson.Null:
		v.V = nil
		v.T = ast.Nil
	case gjson.String:
		v.V = res.String()
		v.T = ast.String
	case gjson.JSON:
		if res.IsObject() {
			if m, ok := res.Value().(map[string]any); ok {
				v.V = m
				v.T = ast.Map
			} else {
				ctx.Regs.ReturnAppend(runtimev2.V{T: ast.Nil}, runtimev2.V{V: false, T: ast.Bool})
				return nil
			}
		} else {
			if l, ok := res.Value().([]any); ok {
				v.V = l
				v.T = ast.List
			} else {
				ctx.Regs.ReturnAppend(runtimev2.V{T: ast.Nil}, runtimev2.V{V: false, T: ast.Bool})
				return nil
			}
		}
	default:
		ctx.Regs.ReturnAppend(
			runtimev2.V{T: ast.Nil},
			runtimev2.V{V: false, T: ast.Bool},
		)
		return nil
	}

	ctx.Regs.ReturnAppend(
		v,
		runtimev2.V{V: true, T: ast.Bool},
	)
	return nil
}
