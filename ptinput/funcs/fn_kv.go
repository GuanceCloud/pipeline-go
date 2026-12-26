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
	"unicode/utf8"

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
	fieldAnchored bool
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
				compiled.fieldAnchored = false
			} else {
				compiled.fieldLit = ""
				compiled.fieldIsLit = false
				compiled.fieldAnchored = regexpHasStartAnchor(re)
			}
		default:
			return runtime.NewRunError(ctx, fmt.Sprintf("param field_split_pattern expect StringLiteral, got %s",
				funcExpr.Param[1].NodeType), funcExpr.NamePos)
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

		matched, errSplit := kvSplitIntoPt(pt, val, includeSet,
			compiled.fieldLit, compiled.fieldIsLit, compiled.fieldAnchored, compiled.fieldSplit,
			compiled.valueLit, compiled.valueIsLit, compiled.valueSplit,
			compiled.trimKey, compiled.trimValue, compiled.prefix)
		if errSplit != nil {
			return runtime.NewRunError(ctx, errSplit.Error(), funcExpr.NamePos)
		}
		ctx.Regs.ReturnAppend(matched, ast.Bool)
		return nil
	}

	if len(funcExpr.Param) == 0 || funcExpr.Param[0] == nil {
		return runtime.NewRunError(ctx, "parameter key is required", funcExpr.NamePos)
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

	fieldSplit := _defaultFieldSplitPattern
	fieldLit, fieldIsLit, fieldAnchored := " ", true, false
	valueSplit := _defaultValueSplitPattern
	valueLit, valueIsLit := "=", true

	// field_split_pattern
	if len(funcExpr.Param) > 1 && funcExpr.Param[1] != nil {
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
			if lit, ok := extractLiteralPattern(p); ok {
				fieldLit, fieldIsLit, fieldAnchored = lit, true, false
			} else {
				fieldLit, fieldIsLit, fieldAnchored = "", false, regexpHasStartAnchor(fieldSplit)
			}
		default:
			return runtime.NewRunError(ctx, fmt.Sprintf("param field_split_pattern expect StringLiteral, got %s",
				funcExpr.Param[1].NodeType), funcExpr.NamePos)
		}
	}

	if len(funcExpr.Param) > 2 && funcExpr.Param[2] != nil {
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
			if lit, ok := extractLiteralPattern(p); ok {
				valueLit, valueIsLit = lit, true
			} else {
				valueLit, valueIsLit = "", false
			}
		default:
			return runtime.NewRunError(ctx, fmt.Sprintf("param value_split_pattern expect StringLiteral, got %s",
				funcExpr.Param[2].NodeType), funcExpr.NamePos)
		}
	}

	var trimKey, trimValue string
	if len(funcExpr.Param) > 3 && funcExpr.Param[3] != nil {
		switch funcExpr.Param[3].NodeType { //nolint:exhaustive
		case ast.TypeStringLiteral:
			trimKey = funcExpr.Param[3].StringLiteral().Val
		default:
			return runtime.NewRunError(ctx, fmt.Sprintf("param trim_key expect StringLiteral, got %s",
				funcExpr.Param[3].NodeType), funcExpr.NamePos)
		}
	}

	if len(funcExpr.Param) > 4 && funcExpr.Param[4] != nil {
		switch funcExpr.Param[4].NodeType { //nolint:exhaustive
		case ast.TypeStringLiteral:
			trimValue = funcExpr.Param[4].StringLiteral().Val
		default:
			return runtime.NewRunError(ctx, fmt.Sprintf("param trim_value expect StringLiteral, got %s",
				funcExpr.Param[4].NodeType), funcExpr.NamePos)
		}
	}

	var includeSet map[string]struct{}
	if len(funcExpr.Param) > 5 && funcExpr.Param[5] != nil {
		switch funcExpr.Param[5].NodeType { //nolint:exhaustive
		case ast.TypeListLiteral, ast.TypeIdentifier:
			v, dt, err := runtime.RunStmt(ctx, funcExpr.Param[5])
			if err != nil {
				return err
			}
			if dt != ast.List {
				break
			}
			if list, ok := v.([]any); ok && len(list) > 0 {
				includeSet = make(map[string]struct{}, len(list))
				for _, k := range list {
					if ks, ok := k.(string); ok {
						includeSet[ks] = struct{}{}
					}
				}
			}
		default:
			return runtime.NewRunError(ctx, fmt.Sprintf("param include_keys expect ListInitExpr or Identifier, got %s",
				funcExpr.Param[5].NodeType), funcExpr.NamePos)
		}
	}

	if len(includeSet) == 0 {
		ctx.Regs.ReturnAppend(false, ast.Bool)
		return nil
	}

	var prefix string
	if len(funcExpr.Param) > 6 && funcExpr.Param[6] != nil {
		switch funcExpr.Param[6].NodeType { //nolint:exhaustive
		case ast.TypeStringLiteral:
			prefix = funcExpr.Param[6].StringLiteral().Val
		default:
			return runtime.NewRunError(ctx, fmt.Sprintf("param prefix expect StringLiteral, got %s",
				funcExpr.Param[6].NodeType), funcExpr.NamePos)
		}
	}

	pt, err := getPoint(ctx.InData())
	if err != nil {
		ctx.Regs.ReturnAppend(false, ast.Bool)
		return nil
	}

	matched, errSplit := kvSplitIntoPt(pt, val, includeSet,
		fieldLit, fieldIsLit, fieldAnchored, fieldSplit,
		valueLit, valueIsLit, valueSplit,
		trimKey, trimValue, prefix)
	if errSplit != nil {
		return runtime.NewRunError(ctx, errSplit.Error(), funcExpr.NamePos)
	}
	ctx.Regs.ReturnAppend(matched, ast.Bool)
	return nil
}

func kvSplitFieldEmit(field string, includeSet map[string]struct{},
	valueLit string, valueIsLit bool, valueSplit *regexp.Regexp,
	trimKey, trimValue, prefix string,
	emit func(key, val string),
) bool {
	if field == "" {
		return false
	}
	var k, v string
	if valueIsLit {
		var ok bool
		k, v, ok = strings.Cut(field, valueLit)
		if !ok {
			return false
		}
	} else {
		loc := valueSplit.FindStringIndex(field)
		if loc == nil {
			return false
		}
		k, v = field[:loc[0]], field[loc[1]:]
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

	emit(k, v)
	return true
}

func kvSplitStream(str string, includeSet map[string]struct{},
	fieldLit string, fieldIsLit, fieldAnchored bool, fieldSplit *regexp.Regexp,
	valueLit string, valueIsLit bool, valueSplit *regexp.Regexp,
	trimKey, trimValue, prefix string,
	emit func(key, val string),
) (bool, error) {
	if str == "" || len(includeSet) == 0 {
		return false, nil
	}
	if len(str) > maxKVSplitInputBytes {
		return false, fmt.Errorf("kv_split input exceeds max size %d bytes", maxKVSplitInputBytes)
	}

	matched := false
	fieldCount := 0
	processField := func(f string) error {
		fieldCount++
		if fieldCount > maxKVSplitFields {
			return fmt.Errorf("kv_split field count exceeds max limit %d", maxKVSplitFields)
		}
		if kvSplitFieldEmit(f, includeSet, valueLit, valueIsLit, valueSplit, trimKey, trimValue, prefix, emit) {
			matched = true
		}
		return nil
	}

	if fieldIsLit {
		litLen := len(fieldLit)
		rem := str
		for {
			idx := strings.Index(rem, fieldLit)
			if idx < 0 {
				if err := processField(rem); err != nil {
					return false, err
				}
				break
			}
			if err := processField(rem[:idx]); err != nil {
				return false, err
			}
			rem = rem[idx+litLen:]
		}
		return matched, nil
	}

	if fieldSplit == nil {
		fieldSplit = _defaultFieldSplitPattern
	}

	// Anchored patterns (^, \A, \b, \B) require matching against the full string;
	// bound FindAllStringIndex to maxKVSplitFields+1 so match-table memory is capped.
	if fieldAnchored {
		matches := fieldSplit.FindAllStringIndex(str, maxKVSplitFields+1)
		if len(matches) >= maxKVSplitFields {
			return false, fmt.Errorf("kv_split field count exceeds max limit %d", maxKVSplitFields)
		}
		beg := 0
		for _, loc := range matches {
			if err := processField(str[beg:loc[0]]); err != nil {
				return false, err
			}
			beg = loc[1]
		}
		if err := processField(str[beg:]); err != nil {
			return false, err
		}
		return matched, nil
	}

	// Zero-allocation streaming equivalent of fieldSplit.Split(str, -1).
	// Matches stdlib regexp.allMatches advancement rules for zero-width matches.
	beg := 0
	searchPos := 0
	prevMatchEnd := -1
	endPos := len(str)
	for searchPos <= endPos {
		rel := fieldSplit.FindStringIndex(str[searchPos:])
		if rel == nil {
			break
		}
		m0 := rel[0] + searchPos
		m1 := rel[1] + searchPos

		// Stdlib regexp.allMatches skips an empty match immediately following
		// a non-empty match ending at the same position.
		if m0 == m1 && m0 == prevMatchEnd {
			if searchPos >= endPos {
				break
			}
			_, w := utf8.DecodeRuneInString(str[searchPos:])
			if w <= 0 {
				w = 1
			}
			searchPos += w
			continue
		}

		if err := processField(str[beg:m0]); err != nil {
			return false, err
		}
		beg = m1
		prevMatchEnd = m1

		if m1 == m0 {
			if searchPos >= endPos {
				break
			}
			_, w := utf8.DecodeRuneInString(str[searchPos:])
			if w <= 0 {
				w = 1
			}
			searchPos += w
		} else {
			searchPos = m1
		}
	}
	if err := processField(str[beg:]); err != nil {
		return false, err
	}
	return matched, nil
}

func kvSplitIntoPt(pt ptinput.PlInputPt, str string, includeSet map[string]struct{},
	fieldLit string, fieldIsLit, fieldAnchored bool, fieldSplit *regexp.Regexp,
	valueLit string, valueIsLit bool, valueSplit *regexp.Regexp,
	trimKey, trimValue, prefix string,
) (bool, error) {
	return kvSplitStream(str, includeSet,
		fieldLit, fieldIsLit, fieldAnchored, fieldSplit,
		valueLit, valueIsLit, valueSplit,
		trimKey, trimValue, prefix,
		func(k, v string) {
			pt.Set(k, v, ast.String)
		},
	)
}
