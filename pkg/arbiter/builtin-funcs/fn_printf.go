package funcs

import (
	"io"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

var FnPrintfDesc = runtimev2.FnDesc{
	Name: "printf",
	Desc: "Output formatted strings to the standard output device.",
	Params: []*runtimev2.Param{
		{
			Name: "format",
			Desc: "String format.",
			Typs: []ast.DType{ast.String},
		},
		{
			Name:     "args",
			Desc:     "Argument list, corresponding to the format specifiers in the format string.",
			Variable: true,
			Typs:     []ast.DType{ast.String, ast.Bool, ast.Int, ast.Float, ast.List, ast.Map},
		},
	},
}

func FnPrintfCheck(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, expr, FnPrintfDesc.Params)
}

func FnPrintf(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	v, _ := ctx.PValue(PStdout)
	stdout, ok := v.(io.Writer)
	if !ok || isNilContextValue(stdout) {
		return nil
	}

	format, err := runtimev2.GetParamString(ctx, expr, FnPrintfDesc.Params, 0)
	if err != nil {
		return err
	}

	args, err := runtimev2.GetParamList(ctx, expr, FnPrintfDesc.Params, 1)
	if err != nil {
		return err
	}

	out, fmtErr := boundedFormat("printf", format, args)
	if fmtErr != nil {
		return runtimev2.NewRunError(ctx, fmtErr.Error(), expr.NamePos)
	}
	_, _ = io.WriteString(stdout, out)

	return nil
}
