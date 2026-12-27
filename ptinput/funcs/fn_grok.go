// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"
	"sync"
	"time"

	"github.com/GuanceCloud/grok"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

const maxPooledGrokBufCap = 256

var (
	grokStrBufPool = sync.Pool{New: func() any { s := make([]string, 0, 16); return &s }}
	grokAnyBufPool = sync.Pool{New: func() any { s := make([]any, 0, 16); return &s }}
)

func acquireGrokStrBuf() (*[]string, []string) {
	p, _ := grokStrBufPool.Get().(*[]string)
	if p == nil {
		return nil, nil
	}
	return p, (*p)[:0]
}

func releaseGrokStrBuf(p *[]string, s []string) {
	for i := range s {
		s[i] = ""
	}
	if p != nil && cap(s) <= maxPooledGrokBufCap {
		*p = s[:0]
		grokStrBufPool.Put(p)
	}
}

func acquireGrokAnyBuf() (*[]any, []any) {
	p, _ := grokAnyBufPool.Get().(*[]any)
	if p == nil {
		return nil, nil
	}
	return p, (*p)[:0]
}

func releaseGrokAnyBuf(p *[]any, s []any) {
	for i := range s {
		s[i] = nil
	}
	if p != nil && cap(s) <= maxPooledGrokBufCap {
		*p = s[:0]
		grokAnyBufPool.Put(p)
	}
}

func GrokChecking(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if funcExpr.Grok != nil {
		return nil
	}

	if len(funcExpr.Param) < 2 || len(funcExpr.Param) > 3 {
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"func %s expected 2 or 3 args", funcExpr.Name), funcExpr.NamePos)
	}

	if len(funcExpr.Param) == 3 {
		switch funcExpr.Param[2].NodeType { //nolint:exhaustive
		case ast.TypeBoolLiteral:
		default:
			return runtime.NewRunError(ctx, fmt.Sprintf(
				"param key expect BoolLiteral, got `%s'",
				funcExpr.Param[2].NodeType), funcExpr.Param[2].StartPos())
		}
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

	gRe, err := grok.CompilePattern(pattern, ctx)
	if err != nil {
		return runtime.NewRunError(ctx, err.Error(), funcExpr.NamePos)
	}
	funcExpr.Grok = gRe
	return nil
}

func Grok(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	grokRe := funcExpr.Grok
	if grokRe == nil {
		ctx.Regs.ReturnAppend(false, ast.Bool)
		return runtime.NewRunError(ctx, "no grok obj", funcExpr.NamePos)
	}
	var err error

	key, err := getKeyName(funcExpr.Param[0])
	if err != nil {
		ctx.Regs.ReturnAppend(false, ast.Bool)
		return runtime.NewRunError(ctx, err.Error(), funcExpr.Param[0].StartPos())
	}

	val, err := ctx.GetKeyConv2Str(key)
	if err != nil {
		ctx.Regs.ReturnAppend(false, ast.Bool)
		return nil
	}

	trimSpace := true
	if len(funcExpr.Param) == 3 {
		switch funcExpr.Param[2].NodeType { //nolint:exhaustive
		case ast.TypeBoolLiteral:
			trimSpace = funcExpr.Param[2].BoolLiteral().Val
		default:
			ctx.Regs.ReturnAppend(false, ast.Bool)
			return runtime.NewRunError(ctx, fmt.Sprintf("param key expect BoolLiteral, got `%s'",
				funcExpr.Param[2].NodeType), funcExpr.Param[2].StartPos())
		}
	}

	if len(val) > maxGrokInputBytes {
		if observer := currentGrokRunObserver(); observer != nil {
			observeGrokRejected(observer, ctx.Name(), funcExpr.NamePos.Ln, funcExpr.NamePos.Col, grokRe.PatternHash(), len(val), "input_too_large")
		}
		ctx.Regs.ReturnAppend(false, ast.Bool)
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"grok input exceeds max size %d bytes", maxGrokInputBytes), funcExpr.NamePos)
	}

	observer := currentGrokRunObserver()
	var start time.Time
	if observer != nil {
		start = time.Now()
	}

	if grokRe.MatchCount() == 0 {
		if observer != nil {
			var meta grok.RunMeta
			_, err = grokRe.RunToWithMeta(val, trimSpace, nil, &meta)
			observeGrokRun(observer, ctx.Name(), funcExpr.NamePos.Ln, funcExpr.NamePos.Col, meta, len(val), err == nil, start)
		} else {
			_, err = grokRe.RunTo(val, trimSpace, nil)
		}
		ctx.Regs.ReturnAppend(err == nil, ast.Bool)
		return nil
	}

	if grokRe.WithTypeInfo() {
		bufPtr, buf := acquireGrokAnyBuf()
		var result []any
		if observer != nil {
			var meta grok.RunMeta
			result, err = grokRe.RunWithTypeInfoToWithMeta(val, trimSpace, buf, &meta)
			observeGrokRun(observer, ctx.Name(), funcExpr.NamePos.Ln, funcExpr.NamePos.Col, meta, len(val), err == nil, start)
		} else {
			result, err = grokRe.RunWithTypeInfoTo(val, trimSpace, buf)
		}
		if err != nil {
			releaseGrokAnyBuf(bufPtr, buf)
			ctx.Regs.ReturnAppend(false, ast.Bool)
			return nil
		}
		for i, v := range result {
			name := grokRe.MatchName(i)
			var dtype ast.DType
			if v == nil {
				dtype = ast.Nil
			} else {
				switch v.(type) {
				case int64:
					dtype = ast.Int
				case float64:
					dtype = ast.Float
				case string:
					dtype = ast.String
				case bool:
					dtype = ast.Bool
				default:
					continue
				}
			}
			if ok := addKey2PtWithVal(ctx.InData(), name, v, dtype, ptinput.KindPtDefault); !ok {
				releaseGrokAnyBuf(bufPtr, result)
				ctx.Regs.ReturnAppend(false, ast.Bool)
				return nil
			}
		}
		releaseGrokAnyBuf(bufPtr, result)
	} else {
		bufPtr, buf := acquireGrokStrBuf()
		var result []string
		if observer != nil {
			var meta grok.RunMeta
			result, err = grokRe.RunToWithMeta(val, trimSpace, buf, &meta)
			observeGrokRun(observer, ctx.Name(), funcExpr.NamePos.Ln, funcExpr.NamePos.Col, meta, len(val), err == nil, start)
		} else {
			result, err = grokRe.RunTo(val, trimSpace, buf)
		}
		if err != nil {
			releaseGrokStrBuf(bufPtr, buf)
			ctx.Regs.ReturnAppend(false, ast.Bool)
			return nil
		}
		for i, v := range result {
			name := grokRe.MatchName(i)
			if ok := addKey2PtWithVal(ctx.InData(), name, v, ast.String, ptinput.KindPtDefault); !ok {
				releaseGrokStrBuf(bufPtr, result)
				ctx.Regs.ReturnAppend(false, ast.Bool)
				return nil
			}
		}
		releaseGrokStrBuf(bufPtr, result)
	}

	ctx.Regs.ReturnAppend(true, ast.Bool)
	return nil
}
