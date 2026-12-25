package funcs

import (
	"encoding/base64"
	"fmt"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

const maxBase64OutputBytes = 16 << 20 // 16 MiB output budget

func b64EncodeBounded(data string) (string, error) {
	if len(data) > maxBase64OutputBytes || base64.StdEncoding.EncodedLen(len(data)) > maxBase64OutputBytes {
		return "", fmt.Errorf("b64enc output exceeds max size %d bytes", maxBase64OutputBytes)
	}
	return base64.StdEncoding.EncodeToString([]byte(data)), nil
}

func b64DecodeBounded(data string) (string, bool, error) {
	if base64.StdEncoding.DecodedLen(len(data)) > maxBase64OutputBytes {
		return "", false, fmt.Errorf("b64dec output exceeds max size %d bytes", maxBase64OutputBytes)
	}
	res, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return "", false, nil
	}
	return string(res), true, nil
}

var FnB64DecDesc = runtimev2.FnDesc{
	Name: "b64dec",
	Desc: "Base64 decoding.",
	Params: []*runtimev2.Param{
		{
			Name: "data",
			Desc: "Data that needs to be base64 decoded.",
			Typs: []ast.DType{ast.String},
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "The decoded string.",
			Typs: []ast.DType{ast.String},
		},
		{
			Desc: "Whether decoding is successful.",
			Typs: []ast.DType{ast.Bool},
		},
	},
}

var FnB64EncDesc = runtimev2.FnDesc{
	Name: "b64enc",
	Desc: "Base64 encoding.",
	Params: []*runtimev2.Param{
		{
			Name: "data",
			Desc: "Data that needs to be base64 encoded.",
			Typs: []ast.DType{ast.String},
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "The encoded string.",
			Typs: []ast.DType{ast.String},
		},
	},
}

func FnB64DecCheck(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, expr, FnB64DecDesc.Params)
}

func FnB64Dec(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	data, err := runtimev2.GetParamString(ctx, funcExpr, FnB64DecDesc.Params, 0)
	if err != nil {
		return err
	}
	res, ok, capErr := b64DecodeBounded(data)
	if capErr != nil {
		return runtimev2.NewRunError(ctx, capErr.Error(), funcExpr.NamePos)
	}
	ctx.Regs.ReturnAppend(
		runtimev2.V{V: res, T: ast.String},
		runtimev2.V{V: ok, T: ast.Bool})
	return nil
}

func FnB64EncCheck(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, expr, FnB64EncDesc.Params)
}

func FnB64Enc(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	data, err := runtimev2.GetParamString(ctx, funcExpr, FnB64EncDesc.Params, 0)
	if err != nil {
		return err
	}
	res, capErr := b64EncodeBounded(data)
	if capErr != nil {
		return runtimev2.NewRunError(ctx, capErr.Error(), funcExpr.NamePos)
	}
	ctx.Regs.ReturnAppend(
		runtimev2.V{V: res, T: ast.String})
	return nil
}
