package funcs

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

const maxStrSplitParts = 100000

func splitStringBounded(text, sep string) ([]any, error) {
	if sep == "" {
		if len(text) == 0 {
			return []any{}, nil
		}
		if len(text) > maxStrSplitParts*utf8.UTFMax {
			return nil, fmt.Errorf("str_split result exceeds max elements %d", maxStrSplitParts)
		}
		n := utf8.RuneCountInString(text)
		if n > maxStrSplitParts {
			return nil, fmt.Errorf("str_split result exceeds max elements %d", maxStrSplitParts)
		}
		out := make([]any, n)
		s := text
		for i := 0; i < n; i++ {
			_, size := utf8.DecodeRuneInString(s)
			out[i] = s[:size]
			s = s[size:]
		}
		return out, nil
	}

	idx := strings.Index(text, sep)
	if idx < 0 {
		return []any{text}, nil
	}

	out := make([]any, 0, 8)
	rem := text
	sepLen := len(sep)
	for {
		if len(out) >= maxStrSplitParts-1 {
			// Still have at least one more separator, so total parts >= maxStrSplitParts+1.
			return nil, fmt.Errorf("str_split result exceeds max elements %d", maxStrSplitParts)
		}
		out = append(out, rem[:idx])
		rem = rem[idx+sepLen:]
		idx = strings.Index(rem, sep)
		if idx < 0 {
			out = append(out, rem)
			return out, nil
		}
	}
}

func splitStringVMBounded(text, sep string) ([]vm.Value, error) {
	if sep == "" {
		if len(text) == 0 {
			return []vm.Value{}, nil
		}
		if len(text) > maxStrSplitParts*utf8.UTFMax {
			return nil, fmt.Errorf("str_split result exceeds max elements %d", maxStrSplitParts)
		}
		n := utf8.RuneCountInString(text)
		if n > maxStrSplitParts {
			return nil, fmt.Errorf("str_split result exceeds max elements %d", maxStrSplitParts)
		}
		out := make([]vm.Value, n)
		s := text
		for i := 0; i < n; i++ {
			_, size := utf8.DecodeRuneInString(s)
			out[i] = vm.StringValue(s[:size])
			s = s[size:]
		}
		return out, nil
	}

	idx := strings.Index(text, sep)
	if idx < 0 {
		return []vm.Value{vm.StringValue(text)}, nil
	}

	out := make([]vm.Value, 0, 8)
	rem := text
	sepLen := len(sep)
	for {
		if len(out) >= maxStrSplitParts-1 {
			return nil, fmt.Errorf("str_split result exceeds max elements %d", maxStrSplitParts)
		}
		out = append(out, vm.StringValue(rem[:idx]))
		rem = rem[idx+sepLen:]
		idx = strings.Index(rem, sep)
		if idx < 0 {
			out = append(out, vm.StringValue(rem))
			return out, nil
		}
	}
}

var FnStrSplitDesc = runtimev2.FnDesc{
	Name: "str_split",
	Desc: "String split.",
	Params: []*runtimev2.Param{
		{
			Name: "text",
			Desc: "String to be split.",
			Typs: []ast.DType{ast.String},
		},
		{
			Name: "sep",
			Desc: "Separator to be used for splitting.",
			Typs: []ast.DType{ast.String},
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "List of strings.",
			Typs: []ast.DType{ast.List},
		},
	},
}

func FnStrSplitCheck(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, funcExpr, FnStrSplitDesc.Params)
}

func FnStrSplit(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	text, err := runtimev2.GetParamString(ctx, funcExpr, FnStrSplitDesc.Params, 0)
	if err != nil {
		return err
	}
	sep, err := runtimev2.GetParamString(ctx, funcExpr, FnStrSplitDesc.Params, 1)
	if err != nil {
		return err
	}

	sLi, capErr := splitStringBounded(text, sep)
	if capErr != nil {
		return runtimev2.NewRunError(ctx, capErr.Error(), funcExpr.NamePos)
	}

	ctx.Regs.ReturnAppend(runtimev2.V{
		V: sLi,
		T: ast.List,
	})
	return nil
}
