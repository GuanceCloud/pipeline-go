// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"
	"regexp"
	"regexp/syntax"
	"strings"
	"sync"

	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

const maxRegexpCacheSize = 1024

var (
	_defaultFieldSplitPattern = regexp.MustCompile(" ")
	_defaultValueSplitPattern = regexp.MustCompile("=")
)

var _regexpCache = reCache{
	m: map[string]*regexp.Regexp{},
}

type reCache struct {
	m map[string]*regexp.Regexp
	sync.RWMutex
}

func (c *reCache) set(p string) error {
	_, err := c.getOrCompile(p)
	return err
}

func (c *reCache) getOrCompile(p string) (*regexp.Regexp, error) {
	if r, ok := c.get(p); ok {
		return r, nil
	}

	r, err := regexp.Compile(p)
	if err != nil {
		return nil, err
	}

	c.Lock()
	defer c.Unlock()

	if c.m == nil {
		c.m = map[string]*regexp.Regexp{}
	}
	if existing, ok := c.m[p]; ok {
		return existing, nil
	}
	if len(c.m) >= maxRegexpCacheSize {
		c.m = make(map[string]*regexp.Regexp, 64)
	}
	c.m[p] = r
	return r, nil
}

func (c *reCache) get(p string) (*regexp.Regexp, bool) {
	c.RLock()
	defer c.RUnlock()
	if c.m != nil {
		v, ok := c.m[p]
		return v, ok
	}

	return nil, false
}

type compiledKVSplitCall struct {
	srcKey        string
	fieldSplit    *regexp.Regexp
	fieldLit      string
	fieldIsLit    bool
	valueSplit    *regexp.Regexp
	valueLit      string
	valueIsLit    bool
	trimKey       string
	trimValue     string
	prefix        string
	includeKeys   map[string]struct{}
	includeStatic bool
}

func extractLiteralPattern(p string) (string, bool) {
	re, err := syntax.Parse(p, syntax.Perl)
	if err != nil {
		return "", false
	}
	if re.Op == syntax.OpLiteral && re.Flags&syntax.FoldCase == 0 && len(re.Rune) > 0 {
		return string(re.Rune), true
	}
	return "", false
}

func staticKVIncludeKeys(node *ast.Node) (map[string]struct{}, bool) {
	if node == nil {
		return nil, true
	}
	if node.NodeType != ast.TypeListLiteral {
		return nil, false
	}

	elems := node.ListLiteral().List
	set := make(map[string]struct{}, len(elems))
	for _, elem := range elems {
		switch elem.NodeType { //nolint:exhaustive
		case ast.TypeStringLiteral:
			set[elem.StringLiteral().Val] = struct{}{}
		case ast.TypeIntegerLiteral, ast.TypeFloatLiteral, ast.TypeBoolLiteral, ast.TypeNilLiteral:
			// runtime ignores non-string elements
		default:
			return nil, false
		}
	}
	return set, true
}

func KVSplitChecking(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if err := normalizeFuncArgsDeprecated(funcExpr, []string{
		"key", "field_split_pattern", "value_split_pattern",
		"trim_key", "trim_value", "include_keys", "prefix",
	}, 1); err != nil {
		return runtime.NewRunError(ctx, err.Error(), funcExpr.NamePos)
	}

	srcKey, err := getKeyName(funcExpr.Param[0])
	if err != nil {
		return runtime.NewRunError(ctx, err.Error(), funcExpr.Param[0].StartPos())
	}

	compiled := &compiledKVSplitCall{
		srcKey:     srcKey,
		fieldSplit: _defaultFieldSplitPattern,
		fieldLit:   " ",
		fieldIsLit: true,
		valueSplit: _defaultValueSplitPattern,
		valueLit:   "=",
		valueIsLit: true,
	}

	// field_split_pattern
	if funcExpr.Param[1] != nil {
		switch funcExpr.Param[1].NodeType { //nolint:exhaustive
		case ast.TypeStringLiteral:
			p := funcExpr.Param[1].StringLiteral().Val
			re, err := _regexpCache.getOrCompile(p)
			if err != nil {
				return runtime.NewRunError(ctx, err.Error(), funcExpr.Param[1].StartPos())
			}
			compiled.fieldSplit = re
			if lit, ok := extractLiteralPattern(p); ok {
				compiled.fieldLit = lit
				compiled.fieldIsLit = true
			} else {
				compiled.fieldLit = ""
				compiled.fieldIsLit = false
			}
		default:
			return runtime.NewRunError(ctx, fmt.Sprintf("param field_split_pattern expect StringLiteral, got %s",
				funcExpr.Param[0].NodeType), funcExpr.NamePos)
		}
	}

	// value_split_pattern
	if funcExpr.Param[2] != nil {
		switch funcExpr.Param[2].NodeType { //nolint:exhaustive
		case ast.TypeStringLiteral:
			p := funcExpr.Param[2].StringLiteral().Val
			re, err := _regexpCache.getOrCompile(p)
			if err != nil {
				return runtime.NewRunError(ctx, err.Error(), funcExpr.Param[2].StartPos())
			}
			compiled.valueSplit = re
			if lit, ok := extractLiteralPattern(p); ok {
				compiled.valueLit = lit
				compiled.valueIsLit = true
			} else {
				compiled.valueLit = ""
				compiled.valueIsLit = false
			}
		default:
			return runtime.NewRunError(ctx, fmt.Sprintf("param value_split_pattern expect StringLiteral, got %s",
				funcExpr.Param[2].NodeType), funcExpr.NamePos)
		}
	}

	if funcExpr.Param[3] != nil {
		switch funcExpr.Param[3].NodeType { //nolint:exhaustive
		case ast.TypeStringLiteral:
			compiled.trimKey = funcExpr.Param[3].StringLiteral().Val
		default:
			return runtime.NewRunError(ctx, fmt.Sprintf("param trim_key expect StringLiteral, got %s",
				funcExpr.Param[3].NodeType), funcExpr.NamePos)
		}
	}

	if funcExpr.Param[4] != nil {
		switch funcExpr.Param[4].NodeType { //nolint:exhaustive
		case ast.TypeStringLiteral:
			compiled.trimValue = funcExpr.Param[4].StringLiteral().Val
		default:
			return runtime.NewRunError(ctx, fmt.Sprintf("param trim_value expect StringLiteral, got %s",
				funcExpr.Param[4].NodeType), funcExpr.NamePos)
		}
	}

	if funcExpr.Param[5] != nil {
		switch funcExpr.Param[5].NodeType { //nolint:exhaustive
		case ast.TypeListLiteral, ast.TypeIdentifier:
		default:
			return runtime.NewRunError(ctx, fmt.Sprintf("param include_keys expect ListInitExpr or Identifier, got %s",
				funcExpr.Param[5].NodeType), funcExpr.NamePos)
		}
	}
	compiled.includeKeys, compiled.includeStatic = staticKVIncludeKeys(funcExpr.Param[5])

	if funcExpr.Param[6] != nil {
		switch funcExpr.Param[6].NodeType { //nolint:exhaustive
		case ast.TypeStringLiteral:
			compiled.prefix = funcExpr.Param[6].StringLiteral().Val
		default:
			return runtime.NewRunError(ctx, fmt.Sprintf("param prefix expect StringLiteral, got %s",
				funcExpr.Param[6].NodeType), funcExpr.NamePos)
		}
	}

	funcExpr.PrivateData = compiled
	return nil
}

func KVSplit(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if compiled, ok := funcExpr.PrivateData.(*compiledKVSplitCall); ok && compiled != nil {
		includeSet := compiled.includeKeys
		if !compiled.includeStatic {
			v, dt, err := runtime.RunStmt(ctx, funcExpr.Param[5])
			if err != nil {
				return err
			}
			if dt == ast.List {
				if list, ok := v.([]any); ok && len(list) > 0 {
					includeSet = make(map[string]struct{}, len(list))
					for _, k := range list {
						if ks, ok := k.(string); ok {
							includeSet[ks] = struct{}{}
						}
					}
				}
			}
		}

		if len(includeSet) == 0 {
			ctx.Regs.ReturnAppend(false, ast.Bool)
			return nil
		}

		val, err := ctx.GetKeyConv2Str(compiled.srcKey)
		if err != nil || val == "" {
			ctx.Regs.ReturnAppend(false, ast.Bool)
			return nil
		}

		pt, err := getPoint(ctx.InData())
		if err != nil {
			ctx.Regs.ReturnAppend(false, ast.Bool)
			return nil
		}

		matched := kvSplitIntoPt(pt, val, includeSet,
			compiled.fieldLit, compiled.fieldIsLit, compiled.fieldSplit,
			compiled.valueLit, compiled.valueIsLit, compiled.valueSplit,
			compiled.trimKey, compiled.trimValue, compiled.prefix)
		ctx.Regs.ReturnAppend(matched, ast.Bool)
		return nil
	}

	key, err := getKeyName(funcExpr.Param[0])
	if err != nil {
		return runtime.NewRunError(ctx, err.Error(), funcExpr.Param[0].StartPos())
	}

	val, err := ctx.GetKeyConv2Str(key)
	if err != nil {
		ctx.Regs.ReturnAppend(false, ast.Bool)
		return nil
	}

	var fieldSplit, valueSplit *regexp.Regexp

	// field_split_pattern
	if funcExpr.Param[1] != nil {
		switch funcExpr.Param[1].NodeType { //nolint:exhaustive
		case ast.TypeStringLiteral:
			p := funcExpr.Param[1].StringLiteral().Val
			var errCompile error
			fieldSplit, errCompile = _regexpCache.getOrCompile(p)
			if errCompile != nil {
				l.Debugf("field split pattern %s not found", p)
				ctx.Regs.ReturnAppend(false, ast.Bool)
				return nil
			}
		default:
			return runtime.NewRunError(ctx, fmt.Sprintf("param field_split_pattern expect StringLiteral, got %s",
				funcExpr.Param[0].NodeType), funcExpr.NamePos)
		}
	}

	if funcExpr.Param[2] != nil {
		switch funcExpr.Param[2].NodeType { //nolint:exhaustive
		case ast.TypeStringLiteral:
			p := funcExpr.Param[2].StringLiteral().Val
			var errCompile error
			valueSplit, errCompile = _regexpCache.getOrCompile(p)
			if errCompile != nil {
				l.Debugf("value split pattern %s not found", p)
				ctx.Regs.ReturnAppend(false, ast.Bool)
				return nil
			}
		default:
			return runtime.NewRunError(ctx, fmt.Sprintf("param value_split_pattern expect StringLiteral, got %s",
				funcExpr.Param[2].NodeType), funcExpr.NamePos)
		}
	}

	var trimKey, trimValue string
	if funcExpr.Param[3] != nil {
		switch funcExpr.Param[3].NodeType { //nolint:exhaustive
		case ast.TypeStringLiteral:
			trimKey = funcExpr.Param[3].StringLiteral().Val
		default:
			return runtime.NewRunError(ctx, fmt.Sprintf("param trim_key expect StringLiteral, got %s",
				funcExpr.Param[3].NodeType), funcExpr.NamePos)
		}
	}

	if funcExpr.Param[4] != nil {
		switch funcExpr.Param[4].NodeType { //nolint:exhaustive
		case ast.TypeStringLiteral:
			trimValue = funcExpr.Param[4].StringLiteral().Val
		default:
			return runtime.NewRunError(ctx, fmt.Sprintf("param trim_value expect StringLiteral, got %s",
				funcExpr.Param[4].NodeType), funcExpr.NamePos)
		}
	}

	var includeKeys []string
	if funcExpr.Param[5] != nil {
		switch funcExpr.Param[5].NodeType { //nolint:exhaustive
		case ast.TypeListLiteral, ast.TypeIdentifier:
			v, dt, err := runtime.RunStmt(ctx, funcExpr.Param[5])
			if err != nil {
				return err
			}
			if dt != ast.List {
				break
			}
			switch v := v.(type) {
			case []any:
				for _, k := range v {
					if k, ok := k.(string); ok {
						includeKeys = append(includeKeys, k)
					}
				}
			default:
			}

		default:
			return runtime.NewRunError(ctx, fmt.Sprintf("param include_keys expect ListInitExpr or Identifier, got %s",
				funcExpr.Param[5].NodeType), funcExpr.NamePos)
		}
	}

	if len(includeKeys) == 0 {
		ctx.Regs.ReturnAppend(false, ast.Bool)
		return nil
	}

	var prefix string
	if funcExpr.Param[6] != nil {
		switch funcExpr.Param[6].NodeType { //nolint:exhaustive
		case ast.TypeStringLiteral:
			prefix = funcExpr.Param[6].StringLiteral().Val
		default:
			return runtime.NewRunError(ctx, fmt.Sprintf("param prefix expect StringLiteral, got %s",
				funcExpr.Param[6].NodeType), funcExpr.NamePos)
		}
	}

	result := kvSplit(val, includeKeys, fieldSplit, valueSplit, trimKey, trimValue, prefix)
	if len(result) == 0 {
		ctx.Regs.ReturnAppend(false, ast.Bool)
		return nil
	}

	for k, v := range result {
		_ = addKey2PtWithVal(ctx.InData(), k, v, ast.String, ptinput.KindPtDefault)
	}

	ctx.Regs.ReturnAppend(true, ast.Bool)
	return nil
}

func kvSplitFieldIntoPt(pt ptinput.PlInputPt, field string, includeSet map[string]struct{},
	valueLit string, valueIsLit bool, valueSplit *regexp.Regexp,
	trimKey, trimValue, prefix string,
) bool {
	var k, v string
	if valueIsLit {
		var ok bool
		k, v, ok = strings.Cut(field, valueLit)
		if !ok {
			return false
		}
	} else {
		keyValue := valueSplit.Split(field, 2)
		if len(keyValue) != 2 {
			return false
		}
		k, v = keyValue[0], keyValue[1]
	}

	if trimKey != "" {
		k = strings.Trim(k, trimKey)
	}
	if k == "" {
		return false
	}

	if _, ok := includeSet[k]; !ok {
		return false
	}

	if trimValue != "" {
		v = strings.Trim(v, trimValue)
	}

	if prefix != "" {
		k = prefix + k
	}
	if k == "_" {
		k = ptinput.Originkey
	}

	pt.Set(k, v, ast.String)
	return true
}

func kvSplitIntoPt(pt ptinput.PlInputPt, str string, includeSet map[string]struct{},
	fieldLit string, fieldIsLit bool, fieldSplit *regexp.Regexp,
	valueLit string, valueIsLit bool, valueSplit *regexp.Regexp,
	trimKey, trimValue, prefix string,
) bool {
	if str == "" || len(includeSet) == 0 {
		return false
	}

	matched := false
	if fieldIsLit {
		litLen := len(fieldLit)
		rem := str
		for {
			idx := strings.Index(rem, fieldLit)
			if idx < 0 {
				if kvSplitFieldIntoPt(pt, rem, includeSet, valueLit, valueIsLit, valueSplit, trimKey, trimValue, prefix) {
					matched = true
				}
				break
			}
			if kvSplitFieldIntoPt(pt, rem[:idx], includeSet, valueLit, valueIsLit, valueSplit, trimKey, trimValue, prefix) {
				matched = true
			}
			rem = rem[idx+litLen:]
		}
		return matched
	}

	fields := fieldSplit.Split(str, -1)
	for _, field := range fields {
		if kvSplitFieldIntoPt(pt, field, includeSet, valueLit, valueIsLit, valueSplit, trimKey, trimValue, prefix) {
			matched = true
		}
	}
	return matched
}

func kvSplit(str string, includeKeys []string, fieldSplit, valueSplit *regexp.Regexp,
	trimKey, trimValue, prefix string,
) map[string]string {
	if str == "" {
		return nil
	}

	if fieldSplit == nil {
		fieldSplit = _defaultFieldSplitPattern
	}

	if valueSplit == nil {
		valueSplit = _defaultValueSplitPattern
	}

	ks := map[string]struct{}{}

	for _, v := range includeKeys {
		ks[v] = struct{}{}
	}

	result := map[string]string{}
	fields := fieldSplit.Split(str, -1)
	for _, field := range fields {
		keyValue := valueSplit.Split(field, 2)

		if len(keyValue) == 2 {
			// trim key
			if tk := strings.Trim(keyValue[0], trimKey); tk != "" {
				keyValue[0] = tk
			} else {
				continue
			}

			// !include ? continue : ;
			if len(ks) > 0 {
				if _, ok := ks[keyValue[0]]; !ok {
					continue
				}
			}

			// trim value
			if trimValue != "" {
				keyValue[1] = strings.Trim(keyValue[1], trimValue)
			}

			// prefix + key
			if prefix != "" {
				keyValue[0] = prefix + keyValue[0]
			}

			// append to result
			result[keyValue[0]] = keyValue[1]
		}
	}
	return result
}
