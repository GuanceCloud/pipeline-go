// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/GuanceCloud/grok"
	"github.com/GuanceCloud/pipeline-go/internal/grokpatterns"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

const (
	maxPooledArbiterGrokBufCap = 256
	maxGrokInputBytes          = grokpatterns.MaxGrokInputBytes
)

type compiledArbiterGrok struct {
	re *grok.GrokRegexp
}

var (
	arbiterGrokStrBufPool = sync.Pool{New: func() any { s := make([]string, 0, 16); return &s }}
	arbiterGrokAnyBufPool = sync.Pool{New: func() any { s := make([]any, 0, 16); return &s }}
)

func acquireArbiterGrokStrBuf() (*[]string, []string) {
	p, _ := arbiterGrokStrBufPool.Get().(*[]string)
	if p == nil {
		return nil, nil
	}
	return p, (*p)[:0]
}

func releaseArbiterGrokStrBuf(p *[]string, s []string) {
	for i := range s {
		s[i] = ""
	}
	if p != nil && cap(s) <= maxPooledArbiterGrokBufCap {
		*p = s[:0]
		arbiterGrokStrBufPool.Put(p)
	}
}

func acquireArbiterGrokAnyBuf() (*[]any, []any) {
	p, _ := arbiterGrokAnyBufPool.Get().(*[]any)
	if p == nil {
		return nil, nil
	}
	return p, (*p)[:0]
}

func releaseArbiterGrokAnyBuf(p *[]any, s []any) {
	for i := range s {
		s[i] = nil
	}
	if p != nil && cap(s) <= maxPooledArbiterGrokBufCap {
		*p = s[:0]
		arbiterGrokAnyBufPool.Put(p)
	}
}

var FnGrokDesc = runtimev2.FnDesc{
	Name: "grok",
	Desc: "Extracts data from a string using a Grok pattern. " +
		"Grok is based on regular expression syntax, and using regular (named) capture groups in a pattern is equivalent to using a pattern in a pattern. " +
		"A valid regular expression is also a valid Grok pattern.",
	Params: []*runtimev2.Param{
		{
			Name: "input",
			Desc: "The input string used to extract data.",
			Typs: []ast.DType{ast.String},
		},
		{
			Name: "pattern",
			Desc: "The pattern used to extract data.",
			Typs: []ast.DType{ast.String},
		},
		{
			Name: "extra_patterns",
			Desc: "Additional patterns for parsing patterns.",
			Typs: []ast.DType{ast.Map},
			Val:  func() any { return map[string]any{} },
		},
		{
			Name: "trim_space",
			Desc: "Whether to trim leading and trailing spaces from the parsed value.",
			Typs: []ast.DType{ast.Bool},
			Val:  func() any { return true },
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "The parsed result.",
			Typs: []ast.DType{ast.Map},
		},
		{
			Desc: "Whether the parsing was successful.",
			Typs: []ast.DType{ast.Bool},
		},
	},
}

func tryCompileStaticArbiterGrok(funcExpr *ast.CallExpr) *compiledArbiterGrok {
	if funcExpr == nil || len(funcExpr.ParamNormalized) < 2 {
		return nil
	}
	patNode := funcExpr.ParamNormalized[1]
	if patNode == nil || patNode.NodeType != ast.TypeStringLiteral {
		return nil
	}
	pattern := patNode.StringLiteral().Val

	var extra map[string]string
	if len(funcExpr.ParamNormalized) > 2 && funcExpr.ParamNormalized[2] != nil {
		extraNode := funcExpr.ParamNormalized[2]
		if extraNode.NodeType != ast.TypeMapLiteral {
			return nil
		}
		kvList := extraNode.MapLiteral().KeyValeList
		for _, kv := range kvList {
			if kv[0] == nil || kv[1] == nil || kv[0].NodeType != ast.TypeStringLiteral {
				return nil
			}
			k := kv[0].StringLiteral().Val
			switch kv[1].NodeType {
			case ast.TypeStringLiteral:
				if extra == nil {
					extra = make(map[string]string, len(kvList))
				}
				extra[k] = kv[1].StringLiteral().Val
			case ast.TypeIntegerLiteral, ast.TypeFloatLiteral, ast.TypeBoolLiteral, ast.TypeNilLiteral:
				// Match runtime map literal overwrite semantics when a later
				// duplicate key replaces a string value with a non-string literal.
				delete(extra, k)
			default:
				return nil
			}
		}
	}

	re, err := lookupGrok(pattern, extra)
	if err != nil || re == nil {
		return nil
	}
	return &compiledArbiterGrok{re: re}
}

func FnGrokCheck(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if err := runtimev2.CheckPassParam(ctx, funcExpr, FnGrokDesc.Params); err != nil {
		return err
	}
	if compiled := tryCompileStaticArbiterGrok(funcExpr); compiled != nil {
		funcExpr.PrivateData = compiled
	}
	return nil
}

var defaultPatterns = runtime.DenormalizedGlobalPatterns

func FnGrok(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	val, err := runtimev2.GetParamString(ctx, funcExpr, FnGrokDesc.Params, 0)
	if err != nil {
		return err
	}

	var grokRe *grok.GrokRegexp
	compiled, _ := funcExpr.PrivateData.(*compiledArbiterGrok)

	var (
		pattern       string
		extraPatterns map[string]any
	)
	if compiled == nil {
		pattern, err = runtimev2.GetParamString(ctx, funcExpr, FnGrokDesc.Params, 1)
		if err != nil {
			return err
		}
		extraPatterns, err = runtimev2.GetParamMap(ctx, funcExpr, FnGrokDesc.Params, 2)
		if err != nil {
			return err
		}
	}

	trim, err := runtimev2.GetParamBool(ctx, funcExpr, FnGrokDesc.Params, 3)
	if err != nil {
		return err
	}

	if len(val) > maxGrokInputBytes {
		return runtimev2.NewRunError(ctx, fmt.Sprintf(
			"grok input exceeds max size %d bytes", maxGrokInputBytes), funcExpr.NamePos)
	}

	if compiled != nil {
		grokRe = compiled.re
	} else {
		var extra map[string]string
		if len(extraPatterns) > 0 {
			for k, v := range extraPatterns {
				if s, ok := v.(string); ok {
					if extra == nil {
						extra = make(map[string]string, len(extraPatterns))
					}
					extra[k] = s
				}
			}
		}

		var runErr error
		grokRe, runErr = lookupGrok(pattern, extra)
		if runErr != nil {
			return runtimev2.NewRunError(ctx, runErr.Error(), funcExpr.NamePos)
		}
	}
	if grokRe == nil {
		ctx.Regs.ReturnAppend(
			runtimev2.V{V: map[string]any(nil), T: ast.Map},
			runtimev2.V{V: false, T: ast.Bool},
		)
		return nil
	}

	if grokRe.MatchCount() == 0 {
		if _, err := grokRe.RunTo(val, trim, nil); err != nil {
			ctx.Regs.ReturnAppend(
				runtimev2.V{V: map[string]any(nil), T: ast.Map},
				runtimev2.V{V: false, T: ast.Bool},
			)
			return nil
		}
		ctx.Regs.ReturnAppend(
			runtimev2.V{V: map[string]any{}, T: ast.Map},
			runtimev2.V{V: true, T: ast.Bool},
		)
		return nil
	}

	var r map[string]any
	if grokRe.WithTypeInfo() {
		bufPtr, buf := acquireArbiterGrokAnyBuf()
		result, err := grokRe.RunWithTypeInfoTo(val, trim, buf)
		if err != nil {
			releaseArbiterGrokAnyBuf(bufPtr, buf)
			ctx.Regs.ReturnAppend(
				runtimev2.V{V: map[string]any(nil), T: ast.Map},
				runtimev2.V{V: false, T: ast.Bool},
			)
			return nil
		}
		r = make(map[string]any, len(result))
		for i, v := range result {
			r[grokRe.MatchName(i)] = v
		}
		releaseArbiterGrokAnyBuf(bufPtr, result)
	} else {
		bufPtr, buf := acquireArbiterGrokStrBuf()
		result, err := grokRe.RunTo(val, trim, buf)
		if err != nil {
			releaseArbiterGrokStrBuf(bufPtr, buf)
			ctx.Regs.ReturnAppend(
				runtimev2.V{V: map[string]any(nil), T: ast.Map},
				runtimev2.V{V: false, T: ast.Bool},
			)
			return nil
		}
		r = make(map[string]any, len(result))
		for i, v := range result {
			r[grokRe.MatchName(i)] = v
		}
		releaseArbiterGrokStrBuf(bufPtr, result)
	}

	ctx.Regs.ReturnAppend(
		runtimev2.V{V: r, T: ast.Map},
		runtimev2.V{V: true, T: ast.Bool},
	)
	return nil
}

func lookupGrok(pattern string, extra map[string]string) (*grok.GrokRegexp, error) {
	if len(extra) == 0 {
		// Fast path: key directly on raw pattern string (preserving :int/:float
		// type annotations that p.Denormalized() strips) and coalesce concurrent
		// cold misses via per-shard singleflight.
		return grokCache.GetOrLoad(pattern, func() (*grok.GrokRegexp, error) {
			norP := PatternStorages{defaultPatterns}
			p, err := grok.DenormalizePattern(strings.Clone(pattern), norP)
			if err != nil {
				return nil, err
			}
			return grok.CompilePattern2(p, norP)
		})
	}

	compileExtra := func() (*grok.GrokRegexp, error) {
		var norP PatternStorages
		if nor, _ := grok.DenormalizePatternsFromMap(extra, defaultPatterns); len(nor) > 0 {
			norP[0] = nor
			norP[1] = defaultPatterns
		} else {
			norP[0] = defaultPatterns
		}
		p, err := grok.DenormalizePattern(pattern, norP)
		if err != nil {
			return nil, err
		}
		return grok.CompilePattern2(p, norP)
	}

	// Bypass cache key construction before allocating if key would exceed maxCachedPatternKeyBytes.
	estKeyLen := len(pattern)
	for k, v := range extra {
		if len(k) > maxCachedPatternKeyBytes-estKeyLen || len(v) > maxCachedPatternKeyBytes-estKeyLen-len(k) {
			return compileExtra()
		}
		estKeyLen += len(k) + len(v)
	}

	cacheKey := buildGrokExtraCacheKey(pattern, extra)
	return grokExtraCache.GetOrLoad(cacheKey, compileExtra)
}

func buildGrokExtraCacheKey(pattern string, extra map[string]string) string {
	var b strings.Builder
	var numBuf [20]byte
	if len(extra) == 1 {
		for k, v := range extra {
			b.Grow(len(pattern) + len(k) + len(v) + 32)
			b.Write(strconv.AppendInt(numBuf[:0], int64(len(pattern)), 10))
			b.WriteByte(':')
			b.WriteString(pattern)
			b.WriteByte(';')
			b.Write(strconv.AppendInt(numBuf[:0], int64(len(k)), 10))
			b.WriteByte(':')
			b.WriteString(k)
			b.WriteByte('=')
			b.Write(strconv.AppendInt(numBuf[:0], int64(len(v)), 10))
			b.WriteByte(':')
			b.WriteString(v)
			return b.String()
		}
	}

	keys := make([]string, 0, len(extra))
	totalLen := len(pattern) + 16
	for k, v := range extra {
		keys = append(keys, k)
		totalLen += len(k) + len(v) + 16
	}
	sort.Strings(keys)

	b.Grow(totalLen)
	b.Write(strconv.AppendInt(numBuf[:0], int64(len(pattern)), 10))
	b.WriteByte(':')
	b.WriteString(pattern)
	for _, k := range keys {
		v := extra[k]
		b.WriteByte(';')
		b.Write(strconv.AppendInt(numBuf[:0], int64(len(k)), 10))
		b.WriteByte(':')
		b.WriteString(k)
		b.WriteByte('=')
		b.Write(strconv.AppendInt(numBuf[:0], int64(len(v)), 10))
		b.WriteByte(':')
		b.WriteString(v)
	}
	return b.String()
}

var (
	grokCache      = newShardedLRU[*grok.GrokRegexp](patternCacheCapacity)
	grokExtraCache = newShardedLRU[*grok.GrokRegexp](patternCacheCapacity)
)

type PatternStorages [2]map[string]*grok.GrokPattern

func (p PatternStorages) GetPattern(str string) (*grok.GrokPattern, bool) {
	for _, v := range p {
		if v, ok := v[str]; ok {
			return v, ok
		}
	}
	return nil, false
}

func (p PatternStorages) SetPattern(string, *grok.GrokPattern) {}
