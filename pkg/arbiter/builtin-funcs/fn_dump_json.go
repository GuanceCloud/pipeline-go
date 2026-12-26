// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"errors"
	"fmt"

	"github.com/goccy/go-json"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

var FnDumpJSONDesc = runtimev2.FnDesc{
	Name: "dump_json",
	Desc: "Returns the JSON encoding of v.",
	Params: []*runtimev2.Param{
		{
			Name: "v",
			Desc: "Object to encode.",
			Typs: ast.AllTyp(),
		},
		{
			Name: "indent",
			Desc: "Indentation prefix.",
			Val: func() any {
				return ""
			},
			Typs: []ast.DType{ast.String},
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "JSON encoding of v.",
			Typs: []ast.DType{ast.String},
		},
		{
			Desc: "Whether decoding is successful.",
			Typs: []ast.DType{ast.Bool},
		},
	},
}

func FnDumpJSONCheck(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, funcExpr, FnDumpJSONDesc.Params)
}

func FnDumpJSON(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	val, err := runtimev2.GetParam(ctx, funcExpr, FnDumpJSONDesc.Params, 0)
	if err != nil {
		return err
	}

	indent, err := runtimev2.GetParamString(ctx, funcExpr, FnDumpJSONDesc.Params, 1)
	if err != nil {
		return err
	}

	data, ok, capErr := dumpJSONBounded(val, indent)
	if capErr != nil {
		return runtimev2.NewRunError(ctx, capErr.Error(), funcExpr.NamePos)
	}
	ctx.Regs.ReturnAppend(runtimev2.V{V: data, T: ast.String}, runtimev2.V{V: ok, T: ast.Bool})
	return nil
}

func dumpJSONBounded(val any, indent string) (string, bool, error) {
	if len(indent) > maxDumpJSONIndentBytes {
		return "", false, fmt.Errorf("dump_json indent exceeds max size %d bytes", maxDumpJSONIndentBytes)
	}
	_, cyclic, exceeds, nonJSON := inspectContainerSize(val, maxDumpJSONOutputBytes, len(indent), false)
	if cyclic || nonJSON {
		return "", false, nil
	}
	if exceeds {
		return "", false, fmt.Errorf("dump_json output exceeds max size %d bytes", maxDumpJSONOutputBytes)
	}

	w := limitedBuffer{limit: maxDumpJSONOutputBytes}
	enc := json.NewEncoder(&w)
	if indent != "" {
		enc.SetIndent("", indent)
	}
	if err := enc.Encode(val); err != nil {
		if errors.Is(err, errLimitedBufferExceeded) {
			return "", false, fmt.Errorf("dump_json output exceeds max size %d bytes", maxDumpJSONOutputBytes)
		}
		return "", false, nil
	}
	if w.buf.Len() > maxDumpJSONOutputBytes {
		return "", false, fmt.Errorf("dump_json output exceeds max size %d bytes", maxDumpJSONOutputBytes)
	}
	return w.buf.String(), true, nil
}
