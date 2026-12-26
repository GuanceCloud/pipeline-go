// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

func CoverChecking(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if len(funcExpr.Param) != 2 {
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"func %s expects 2 args", funcExpr.Name), funcExpr.NamePos)
	}

	if _, err := getKeyName(funcExpr.Param[0]); err != nil {
		return runtime.NewRunError(ctx, err.Error(), funcExpr.Param[0].StartPos())
	}

	if funcExpr.Param[1].NodeType != ast.TypeListLiteral {
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"param range expects ListInitExpr, got %s", funcExpr.Param[1].NodeType),
			funcExpr.Param[1].StartPos())
	}

	set := funcExpr.Param[1].ListLiteral()

	if len(set.List) != 2 {
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"param between range value `%v' is not expected", funcExpr.Param[1]),
			funcExpr.Param[1].StartPos())
	}

	if (set.List[0].NodeType != ast.TypeFloatLiteral && set.List[0].NodeType != ast.TypeIntegerLiteral) ||
		(set.List[1].NodeType != ast.TypeFloatLiteral && set.List[1].NodeType != ast.TypeIntegerLiteral) {
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"range value `%v' is not expected", set), funcExpr.Param[1].StartPos())
	}

	return nil
}

func Cover(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if len(funcExpr.Param) != 2 {
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"func %s expects 2 args", funcExpr.Name), funcExpr.NamePos)
	}

	key, err := getKeyName(funcExpr.Param[0])
	if err != nil {
		return runtime.NewRunError(ctx, err.Error(), funcExpr.Param[0].StartPos())
	}

	if funcExpr.Param[1].NodeType != ast.TypeListLiteral {
		return nil
	}

	set := funcExpr.Param[1].ListLiteral()

	var start, end int

	if len(set.List) != 2 {
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"param between range value `%v' is not expected", set),
			funcExpr.Param[1].StartPos())
	}

	switch set.List[0].NodeType { //nolint:exhaustive
	case ast.TypeIntegerLiteral:
		start = int(set.List[0].IntegerLiteral().Val)
	case ast.TypeFloatLiteral:
		start = int(set.List[0].FloatLiteral().Val)
	default:
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"range value `%v' is not expected", set),
			funcExpr.Param[1].StartPos())
	}

	switch set.List[1].NodeType { //nolint:exhaustive
	case ast.TypeIntegerLiteral:
		end = int(set.List[1].IntegerLiteral().Val)
	case ast.TypeFloatLiteral:
		end = int(set.List[1].FloatLiteral().Val)
	default:
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"range value `%v' is not expected", set),
			funcExpr.Param[1].StartPos())
	}

	cont1, err := ctx.GetKey(key)
	if err != nil {
		l.Debugf("key `%v' not exist, ignored", key)
		return nil //nolint:nilerr
	}

	var cont string

	switch v := cont1.Value.(type) {
	case string:
		cont = v
	default:
		return nil
	}

	masked, ok := coverString(cont, start, end)
	if !ok {
		l.Debug("invalid cover range")
		return nil
	}

	_ = addKey2PtWithVal(ctx.InData(), key, masked,
		ast.String, ptinput.KindPtDefault)

	return nil
}

func coverString(cont string, start, end int) (string, bool) {
	ascii := true
	for i := 0; i < len(cont); i++ {
		if cont[i] >= utf8.RuneSelf {
			ascii = false
			break
		}
	}

	runeCount := len(cont)
	if !ascii {
		runeCount = utf8.RuneCountInString(cont)
	}

	if end > runeCount {
		end = runeCount
	}

	// end less than 0 become greater than 0
	if end < 0 {
		end += runeCount + 1
	}
	// start less than 0 become greater than 0
	if start <= 0 {
		start += runeCount + 1
	}

	// unreasonable subscript
	if start > end {
		return "", false
	}

	lo := start - 1
	if lo < 0 {
		lo = 0
	}
	hi := end
	if hi > runeCount {
		hi = runeCount
	}

	if lo >= hi {
		return cont, true
	}
	if ascii {
		var b strings.Builder
		b.Grow(len(cont))
		b.WriteString(cont[:lo])
		for i := lo; i < hi; i++ {
			b.WriteByte('*')
		}
		b.WriteString(cont[hi:])
		return b.String(), true
	}

	var b strings.Builder
	b.Grow(len(cont))
	runeIdx := 0
	bytePos := 0
	for bytePos < len(cont) && runeIdx < lo {
		_, size := utf8.DecodeRuneInString(cont[bytePos:])
		bytePos += size
		runeIdx++
	}
	if bytePos > 0 {
		b.WriteString(cont[:bytePos])
	}
	for bytePos < len(cont) && runeIdx < hi {
		r, size := utf8.DecodeRuneInString(cont[bytePos:])
		if r >= utf8.RuneSelf && unicode.Is(unicode.Han, r) {
			b.WriteString("＊")
		} else {
			b.WriteByte('*')
		}
		bytePos += size
		runeIdx++
	}
	if bytePos < len(cont) {
		b.WriteString(cont[bytePos:])
	}
	return b.String(), true
}
