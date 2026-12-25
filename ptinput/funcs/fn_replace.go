// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"
	"reflect"
	"regexp"
	"strings"

	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

const maxReplaceOutputBytes = 16 << 20 // 16 MiB output budget

// boundedReplaceAllString applies re.ReplaceAllString while rejecting outputs
// that would exceed maxReplaceOutputBytes before allocating an unbounded buffer.
func boundedReplaceAllString(re *regexp.Regexp, src, repl string) (string, bool) {
	// Fast path: when even replacing every byte position cannot exceed the cap,
	// delegate directly to stdlib ReplaceAllString.
	if len(repl) <= 1 && len(src) <= maxReplaceOutputBytes {
		return re.ReplaceAllString(src, repl), true
	}
	matches := re.FindAllStringSubmatchIndex(src, -1)
	if len(matches) == 0 {
		return src, true
	}
	var out strings.Builder
	var expanded []byte
	last := 0
	for _, loc := range matches {
		litLen := loc[0] - last
		expanded = re.ExpandString(expanded[:0], repl, src, loc)
		if litLen+len(expanded) > maxReplaceOutputBytes-out.Len() {
			return "", false
		}
		out.WriteString(src[last:loc[0]])
		out.Write(expanded)
		last = loc[1]
	}
	tailLen := len(src) - last
	if tailLen > maxReplaceOutputBytes-out.Len() {
		return "", false
	}
	out.WriteString(src[last:])
	return out.String(), true
}

func ReplaceChecking(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if len(funcExpr.Param) != 3 {
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"func %s expects 3 args", funcExpr.Name), funcExpr.NamePos)
	}

	if _, err := getKeyName(funcExpr.Param[0]); err != nil {
		return runtime.NewRunError(ctx, err.Error(), funcExpr.Param[0].StartPos())
	}

	var pattern string
	switch funcExpr.Param[1].NodeType { //nolint:exhaustive
	case ast.TypeStringLiteral:
		pattern = funcExpr.Param[1].StringLiteral().Val
	default:
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"expect StringLiteral, got %s",
			funcExpr.Param[1].NodeType), funcExpr.Param[1].StartPos())
	}

	reg, err := regexp.Compile(pattern)
	if err != nil {
		return runtime.NewRunError(ctx, fmt.Sprintf("regular expression %s parse err: %s",
			reflect.TypeOf(funcExpr.Param[1]).String(), err.Error()), funcExpr.Param[1].StartPos())
	}

	funcExpr.PrivateData = reg

	switch funcExpr.Param[2].NodeType { //nolint:exhaustive
	case ast.TypeStringLiteral:
	default:
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"expect StringLiteral, got %s",
			funcExpr.Param[2].NodeType), funcExpr.Param[2].StartPos())
	}
	return nil
}

func Replace(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	reg, ok := funcExpr.PrivateData.(*regexp.Regexp)
	if !ok {
		return runtime.NewRunError(ctx, "regexp obj not found", funcExpr.Param[1].StartPos())
	}

	if len(funcExpr.Param) != 3 {
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"func %s expects 3 args", funcExpr.Name), funcExpr.NamePos)
	}

	key, err := getKeyName(funcExpr.Param[0])
	if err != nil {
		return runtime.NewRunError(ctx, err.Error(), funcExpr.Param[0].StartPos())
	}

	var dz string

	switch funcExpr.Param[2].NodeType { //nolint:exhaustive
	case ast.TypeStringLiteral:
		dz = funcExpr.Param[2].StringLiteral().Val
	default:
		return runtime.NewRunError(ctx, fmt.Sprintf("expect StringLiteral, got %s",
			funcExpr.Param[2].NodeType), funcExpr.Param[2].StartPos())
	}

	cont, err := ctx.GetKeyConv2Str(key)
	if err != nil {
		l.Debugf("key `%v' not exist, ignored", key)
		return nil //nolint:nilerr
	}

	newCont, ok := boundedReplaceAllString(reg, cont, dz)
	if !ok {
		return runtime.NewRunError(ctx, fmt.Sprintf("replace output exceeds max size %d bytes", maxReplaceOutputBytes), funcExpr.NamePos)
	}
	if newCont != cont {
		_ = addKey2PtWithVal(ctx.InData(), key, newCont, ast.String, ptinput.KindPtDefault)
	}

	return nil
}
