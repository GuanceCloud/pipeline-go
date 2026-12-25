// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"sort"
	"strconv"
	"strings"

	"github.com/GuanceCloud/grok"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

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

func FnGrokCheck(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, funcExpr, FnGrokDesc.Params)
}

var defaultPatterns = runtime.DenormalizedGlobalPatterns

func FnGrok(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	val, err := runtimev2.GetParamString(ctx, funcExpr, FnGrokDesc.Params, 0)
	if err != nil {
		return err
	}

	pattern, err := runtimev2.GetParamString(ctx, funcExpr, FnGrokDesc.Params, 1)
	if err != nil {
		return err
	}

	extraPatterns, err := runtimev2.GetParamMap(ctx, funcExpr, FnGrokDesc.Params, 2)
	if err != nil {
		return err
	}

	trim, err := runtimev2.GetParamBool(ctx, funcExpr, FnGrokDesc.Params, 3)
	if err != nil {
		return err
	}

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

	grokRe, runErr := lookupGrok(pattern, extra)
	if runErr != nil {
		return runtimev2.NewRunError(ctx, runErr.Error(), funcExpr.NamePos)
	}
	if grokRe == nil {
		ctx.Regs.ReturnAppend(
			runtimev2.V{V: map[string]any(nil), T: ast.Map},
			runtimev2.V{V: false, T: ast.Bool},
		)
		return nil
	}

	var r map[string]any
	if grokRe.WithTypeInfo() {
		result, err := grokRe.RunWithTypeInfo(val, trim)
		if err != nil {
			ctx.Regs.ReturnAppend(
				runtimev2.V{V: map[string]any(nil), T: ast.Map},
				runtimev2.V{V: false, T: ast.Bool},
			)
			return nil
		}
		names := grokRe.MatchNames()
		r = make(map[string]any, len(names))
		for i, name := range names {
			r[name] = result[i]
		}
	} else {
		result, err := grokRe.Run(val, trim)
		if err != nil {
			ctx.Regs.ReturnAppend(
				runtimev2.V{V: map[string]any(nil), T: ast.Map},
				runtimev2.V{V: false, T: ast.Bool},
			)
			return nil
		}
		names := grokRe.MatchNames()
		r = make(map[string]any, len(names))
		for i, name := range names {
			r[name] = result[i]
		}
	}

	ctx.Regs.ReturnAppend(
		runtimev2.V{V: r, T: ast.Map},
		runtimev2.V{V: true, T: ast.Bool},
	)
	return nil
}

func lookupGrok(pattern string, extra map[string]string) (*grok.GrokRegexp, error) {
	var grokRe *grok.GrokRegexp

	if len(extra) == 0 {
		// Fast path: key directly on raw pattern string (preserving :int/:float
		// type annotations that p.Denormalized() strips) and skip extra-map
		// denormalization & pattern denormalization on cache hits.
		if v, ok := grokCache.Get(pattern); ok && v != nil {
			grokRe = v
		} else {
			norP := PatternStorages{defaultPatterns}
			p, err := grok.DenormalizePattern(pattern, norP)
			if err != nil {
				return nil, err
			}
			r, err := grok.CompilePattern2(p, norP)
			if err != nil {
				return nil, err
			}
			grokRe = r
			grokCache.Set(pattern, r)
		}
	} else {
		cacheKey := buildGrokExtraCacheKey(pattern, extra)
		if v, ok := grokExtraCache.Get(cacheKey); ok && v != nil {
			grokRe = v
		} else {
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
			r, err := grok.CompilePattern2(p, norP)
			if err != nil {
				return nil, err
			}
			grokRe = r
			grokExtraCache.Set(cacheKey, r)
		}
	}

	return grokRe, nil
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
