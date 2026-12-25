// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"

	"github.com/goccy/go-json"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

func loadJSONBounded(val string) (any, ast.DType, bool, error) {
	if len(val) > maxJSONInputBytes {
		return nil, ast.Nil, false, fmt.Errorf("load_json input exceeds max size %d bytes", maxJSONInputBytes)
	}
	if jsonExceedsDepth(val, maxJSONNestingDepth) {
		return nil, ast.Nil, false, nil
	}
	var m any
	if err := json.Unmarshal([]byte(val), &m); err != nil {
		return nil, ast.Nil, false, nil
	}
	v, dtype := ast.DectDataType(m)
	return v, dtype, true, nil
}

var FnLoadJSONDesc = runtimev2.FnDesc{
	Name: "load_json",
	Desc: "Unmarshal json string",
	Params: []*runtimev2.Param{
		{
			Name: "val",
			Desc: "JSON string.",
			Typs: []ast.DType{ast.String},
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "Unmarshal result.",
			Typs: ast.AllTyp(),
		},
		{
			Desc: "Unmarshal status.",
			Typs: []ast.DType{ast.Bool},
		},
	},
}

func FnLoadJSONCheck(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, funcExpr, FnLoadJSONDesc.Params)
}

func FnLoadJSON(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	val, err := runtimev2.GetParamString(ctx, funcExpr, FnLoadJSONDesc.Params, 0)
	if err != nil {
		return err
	}

	m, dtype, ok, capErr := loadJSONBounded(val)
	if capErr != nil {
		return runtimev2.NewRunError(ctx, capErr.Error(), funcExpr.NamePos)
	}
	ctx.Regs.ReturnAppend(
		runtimev2.V{V: m, T: dtype},
		runtimev2.V{V: ok, T: ast.Bool},
	)
	return nil
}
