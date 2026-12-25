// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"
	"strings"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

const maxStrJoinOutputBytes = 16 << 20 // 16 MiB output budget

func joinStringsBounded(val []any, sep string) (string, error) {
	var (
		firstStr string
		totalLen int
		count    int
	)
	for _, v := range val {
		s, ok := v.(string)
		if !ok {
			continue
		}
		if count == 0 {
			firstStr = s
			if len(s) > maxStrJoinOutputBytes {
				return "", fmt.Errorf("str_join output exceeds max size %d bytes", maxStrJoinOutputBytes)
			}
			totalLen = len(s)
		} else {
			if len(sep) > maxStrJoinOutputBytes-totalLen || len(s) > maxStrJoinOutputBytes-totalLen-len(sep) {
				return "", fmt.Errorf("str_join output exceeds max size %d bytes", maxStrJoinOutputBytes)
			}
			totalLen += len(sep) + len(s)
		}
		count++
	}

	switch count {
	case 0:
		return "", nil
	case 1:
		return firstStr, nil
	default:
		var b strings.Builder
		b.Grow(totalLen)
		wrote := false
		for _, v := range val {
			if s, ok := v.(string); ok {
				if wrote {
					b.WriteString(sep)
				}
				b.WriteString(s)
				wrote = true
			}
		}
		return b.String(), nil
	}
}

func joinVMStringsBounded(list []vm.Value, sep string) (string, error) {
	var (
		firstStr string
		totalLen int
		count    int
	)
	for _, elem := range list {
		if elem.Kind != vm.KindString {
			continue
		}
		s := elem.Str
		if count == 0 {
			firstStr = s
			if len(s) > maxStrJoinOutputBytes {
				return "", fmt.Errorf("str_join output exceeds max size %d bytes", maxStrJoinOutputBytes)
			}
			totalLen = len(s)
		} else {
			if len(sep) > maxStrJoinOutputBytes-totalLen || len(s) > maxStrJoinOutputBytes-totalLen-len(sep) {
				return "", fmt.Errorf("str_join output exceeds max size %d bytes", maxStrJoinOutputBytes)
			}
			totalLen += len(sep) + len(s)
		}
		count++
	}

	switch count {
	case 0:
		return "", nil
	case 1:
		return firstStr, nil
	default:
		var b strings.Builder
		b.Grow(totalLen)
		wrote := false
		for _, elem := range list {
			if elem.Kind == vm.KindString {
				if wrote {
					b.WriteString(sep)
				}
				b.WriteString(elem.Str)
				wrote = true
			}
		}
		return b.String(), nil
	}
}

var FnStrJoinDesc = runtimev2.FnDesc{
	Name: "str_join",
	Desc: "String join.",
	Params: []*runtimev2.Param{
		{
			Name: "li",
			Desc: "List to be joined with separator. The elements type need to be string, if not, they will be ignored.",
			Typs: []ast.DType{ast.List},
		},
		{
			Name: "sep",
			Desc: "Separator to be used between elements.",
			Typs: []ast.DType{ast.String},
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "Joined string.",
			Typs: []ast.DType{ast.String},
		},
	},
}

func FnStrJoinCheck(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, funcExpr, FnStrJoinDesc.Params)
}

func FnStrJoin(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	val, err := runtimev2.GetParamList(ctx, funcExpr, FnStrJoinDesc.Params, 0)
	if err != nil {
		return err
	}
	sep, err := runtimev2.GetParamString(ctx, funcExpr, FnStrJoinDesc.Params, 1)
	if err != nil {
		return err
	}

	r, capErr := joinStringsBounded(val, sep)
	if capErr != nil {
		return runtimev2.NewRunError(ctx, capErr.Error(), funcExpr.NamePos)
	}

	ctx.Regs.ReturnAppend(runtimev2.V{
		V: r,
		T: ast.String,
	})

	return nil
}
