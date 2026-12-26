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
	"github.com/tidwall/gjson"
)

const (
	maxGJSONPathBytes         = 4096
	maxGJSONPipeStages        = 4
	maxGJSONMultipathBranches = 64
	maxGJSONPrettyArgBytes    = 64
)

func isKnownGJSONModifier(name string) bool {
	switch name {
	case "pretty", "this", "ugly", "reverse", "flatten", "keys", "values",
		"join", "valid", "fromstr", "tostr", "group", "dig":
		return true
	}
	return false
}

func scanGJSONModName(s string, atIdx int) (name string, endIdx int) {
	nameStart := atIdx + 1
	endIdx = nameStart
	for endIdx < len(s) {
		ch := s[endIdx]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' {
			endIdx++
		} else {
			break
		}
	}
	return s[nameStart:endIdx], endIdx
}

func isDotPipeAhead(jpath string, dotIdx int) bool {
	if dotIdx+1 >= len(jpath) {
		return false
	}
	next := jpath[dotIdx+1]
	if next == '[' || next == '{' {
		return true
	}
	if next == '@' {
		modName, _ := scanGJSONModName(jpath, dotIdx+1)
		return isKnownGJSONModifier(modName)
	}
	return false
}

func validateGJSONPath(jsonStr, jpath string) error {
	if len(jpath) > maxGJSONPathBytes {
		return fmt.Errorf("gjson path exceeds max size %d bytes", maxGJSONPathBytes)
	}
	if !strings.ContainsAny(jpath, "[{|@") {
		return nil
	}

	// Scan jpath matching tidwall/gjson's syntax:
	// - Queries open ONLY on `#(` (bare `(` is a literal key char).
	// - Quoted strings `"` are delimiters ONLY inside `#(...)` or modifier JSON args
	//   (bare `"` in key paths is a literal key char).
	// - Pipe stages split on `|` and on dot-pipes (`.[`, `.{`, `.@<mod>`).
	// - Pipes, multipaths, and modifiers are still counted even inside `#(...)`
	//   so query sub-paths cannot smuggle exponential amplification bombs.
	var stages []string
	stageStart := 0
	inStr := false
	parenDepth := 0
	mpDepth := 0
	pipeCount := 0
	tostrCount := 0
	hasPretty := false
	hasGroup := false
	prettyIndent := 2

	for i := 0; i < len(jpath); i++ {
		c := jpath[i]
		if c == '\\' {
			i++
			continue
		}
		if inStr {
			if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			if parenDepth > 0 {
				inStr = true
			}
		case '(':
			if i > 0 && jpath[i-1] == '#' {
				parenDepth++
			}
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
		case '[', '{':
			mpDepth++
		case ']', '}':
			if mpDepth > 0 {
				mpDepth--
			}
		case '|':
			pipeCount++
			if pipeCount > maxGJSONPipeStages {
				return fmt.Errorf("gjson path exceeds max pipe stages %d", maxGJSONPipeStages)
			}
			if parenDepth == 0 && mpDepth == 0 {
				stages = append(stages, jpath[stageStart:i])
				stageStart = i + 1
			}
		case '.':
			if isDotPipeAhead(jpath, i) {
				pipeCount++
				if pipeCount > maxGJSONPipeStages {
					return fmt.Errorf("gjson path exceeds max pipe stages %d", maxGJSONPipeStages)
				}
				if parenDepth == 0 && mpDepth == 0 {
					stages = append(stages, jpath[stageStart:i])
					stageStart = i + 1
				}
			}
		case '@':
			modName, nameEnd := scanGJSONModName(jpath, i)
			if !isKnownGJSONModifier(modName) {
				continue
			}
			switch modName {
			case "pretty":
				hasPretty = true
			case "tostr":
				tostrCount++
				if tostrCount > 2 {
					return fmt.Errorf("gjson @tostr modifier count exceeds max limit 2")
				}
			case "group":
				hasGroup = true
			}
			if nameEnd < len(jpath) && jpath[nameEnd] == ':' {
				argEnd, closed := scanModifierArgEnd(jpath, nameEnd+1)
				if !closed {
					return fmt.Errorf("gjson modifier argument is unclosed")
				}
				arg := jpath[nameEnd+1 : argEnd]
				if modName == "pretty" {
					if len(arg) > maxGJSONPrettyArgBytes {
						return fmt.Errorf("gjson @pretty options exceed max size %d bytes", maxGJSONPrettyArgBytes)
					}
					if ind := gjson.Get(arg, "indent"); ind.Exists() && len(ind.String()) > prettyIndent {
						prettyIndent = len(ind.String())
					}
					if pref := gjson.Get(arg, "prefix"); pref.Exists() && len(pref.String()) > 0 {
						prettyIndent += len(pref.String())
					}
				}
				i = argEnd - 1
			}
		}
	}
	if inStr || parenDepth != 0 {
		return fmt.Errorf("gjson path contains unclosed query or string")
	}
	stages = append(stages, jpath[stageStart:])

	// Compute worst-case multiplicative multipath fan-out across pipe stages.
	totalFanout := 1
	anyNested := false
	for _, st := range stages {
		branches, nested, err := gjsonStageFanout(st)
		if err != nil {
			return err
		}
		if nested {
			anyNested = true
		}
		if branches > maxGJSONMultipathBranches || totalFanout > maxGJSONMultipathBranches/branches {
			return fmt.Errorf("gjson multipath fan-out exceeds max limit %d", maxGJSONMultipathBranches)
		}
		totalFanout *= branches
	}

	modBudget := maxJSONInputBytes / totalFanout
	if hasPretty {
		if estimatePrettyJSONExceeds(jsonStr, prettyIndent, modBudget) {
			return fmt.Errorf("gjson result exceeds max size %d bytes", maxJSONInputBytes)
		}
	}
	if tostrCount > 0 {
		limit := modBudget
		if tostrCount > 1 {
			limit = modBudget / 6
		}
		if jsonStringLenBounded(jsonStr, limit) > limit {
			return fmt.Errorf("gjson result exceeds max size %d bytes", maxJSONInputBytes)
		}
	}
	if hasGroup {
		if estimateGroupJSONExceeds(jsonStr, modBudget) {
			return fmt.Errorf("gjson result exceeds max size %d bytes", maxJSONInputBytes)
		}
	}

	// Guard multipath expansion before gjson.Get allocates combined buffers.
	if totalFanout > 1 && len(jsonStr) > maxJSONInputBytes/totalFanout {
		if len(stages) == 1 && !anyNested {
			// Single flat multipath: probe sub-path sizes without allocating
			// a combined buffer so extracting many tiny fields from a large
			// document still succeeds while duplicating huge fields is rejected.
			if err := checkFlatMultipathBudget(jsonStr, stages[0], maxJSONInputBytes); err != nil {
				return err
			}
		} else {
			return fmt.Errorf("gjson result exceeds max size %d bytes", maxJSONInputBytes)
		}
	}
	return nil
}

func scanModifierArgEnd(jpath string, start int) (int, bool) {
	if start >= len(jpath) {
		return start, true
	}
	// JSON object/array/string modifier argument (matching gjson execModifier).
	if jpath[start] == '{' || jpath[start] == '[' || jpath[start] == '"' {
		inStr := jpath[start] == '"'
		depth := 0
		if !inStr {
			depth = 1
		}
		for i := start + 1; i < len(jpath); i++ {
			c := jpath[i]
			if c == '\\' {
				i++
				continue
			}
			if inStr {
				if c == '"' {
					inStr = false
					if depth == 0 {
						return i + 1, true
					}
				}
				continue
			}
			switch c {
			case '"':
				inStr = true
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
		}
		return len(jpath), false
	}
	// Simple non-JSON modifier argument terminated by `|`, `,`, `]`, `}`, or `)`.
	for i := start; i < len(jpath); i++ {
		c := jpath[i]
		if c == '\\' {
			i++
			continue
		}
		if c == '|' || c == ',' || c == ']' || c == '}' || c == ')' {
			return i, true
		}
	}
	return len(jpath), true
}

func gjsonStageFanout(stage string) (branches int, nested bool, err error) {
	branches = 1
	inStr := false
	parenDepth := 0
	var stack []int // per-open multipath frame comma count + 1
	for i := 0; i < len(stage); i++ {
		c := stage[i]
		if c == '\\' {
			i++
			continue
		}
		if inStr {
			if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			if parenDepth > 0 {
				inStr = true
			}
		case '(':
			if i > 0 && stage[i-1] == '#' {
				parenDepth++
			}
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
		case '@':
			// Skip validated modifier option payload (e.g. @pretty:{"sortKeys":true})
			// only for known GJSON modifiers so unknown keys like `@foo:{` cannot
			// swallow subsequent multipaths or pipes.
			modName, nameEnd := scanGJSONModName(stage, i)
			if isKnownGJSONModifier(modName) && nameEnd < len(stage) && stage[nameEnd] == ':' {
				argEnd, closed := scanModifierArgEnd(stage, nameEnd+1)
				if !closed {
					return 0, nested, fmt.Errorf("gjson modifier argument is unclosed")
				}
				i = argEnd - 1
			}
		case '[', '{':
			if len(stack) > 0 {
				nested = true
			}
			stack = append(stack, 1)
		case ',':
			if len(stack) > 0 {
				stack[len(stack)-1]++
				if stack[len(stack)-1] > maxGJSONMultipathBranches {
					return 0, nested, fmt.Errorf("gjson multipath fan-out exceeds max limit %d", maxGJSONMultipathBranches)
				}
			}
		case ']', '}':
			if len(stack) > 0 {
				cnt := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if len(stack) > 0 {
					// Nested multipath inside another multipath adds its leaf count.
					stack[len(stack)-1] += cnt - 1
					if stack[len(stack)-1] > maxGJSONMultipathBranches {
						return 0, nested, fmt.Errorf("gjson multipath fan-out exceeds max limit %d", maxGJSONMultipathBranches)
					}
				} else {
					if branches > maxGJSONMultipathBranches/cnt {
						return 0, nested, fmt.Errorf("gjson multipath fan-out exceeds max limit %d", maxGJSONMultipathBranches)
					}
					branches *= cnt
				}
			}
		}
	}
	if inStr || parenDepth != 0 {
		return 0, nested, fmt.Errorf("gjson path contains unclosed query or string")
	}
	for len(stack) > 0 {
		cnt := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if branches > maxGJSONMultipathBranches/cnt {
			return 0, nested, fmt.Errorf("gjson multipath fan-out exceeds max limit %d", maxGJSONMultipathBranches)
		}
		branches *= cnt
	}
	return branches, nested, nil
}

func checkFlatMultipathBudget(jsonStr, stage string, maxBytes int) error {
	s := strings.TrimSpace(stage)
	if len(s) < 2 || !((s[0] == '[' && s[len(s)-1] == ']') || (s[0] == '{' && s[len(s)-1] == '}')) {
		return fmt.Errorf("gjson result exceeds max size %d bytes", maxBytes)
	}
	isObj := s[0] == '{'
	inner := s[1 : len(s)-1]
	total := 2
	inStr := false
	parenDepth := 0
	start := 0
	evalPart := func(part string) error {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil
		}
		keyLen := 0
		subPath := part
		if isObj {
			// Handle optional `key:path` alias syntax.
			if k, p, ok := splitMultipathAlias(part); ok {
				keyLen = len(k) + 3
				subPath = strings.TrimSpace(p)
			} else {
				keyLen = len(part) + 3
			}
		}
		if subPath == "" || strings.ContainsAny(subPath, "[{|@") {
			return fmt.Errorf("gjson result exceeds max size %d bytes", maxBytes)
		}
		r := gjson.Get(jsonStr, subPath)
		delta := keyLen + len(r.Raw) + 1
		if delta > maxBytes-total {
			return fmt.Errorf("gjson result exceeds max size %d bytes", maxBytes)
		}
		total += delta
		return nil
	}

	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if c == '\\' {
			i++
			continue
		}
		if inStr {
			if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			if parenDepth > 0 {
				inStr = true
			}
		case '(':
			if i > 0 && inner[i-1] == '#' {
				parenDepth++
			}
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
		case ',':
			if parenDepth == 0 {
				if err := evalPart(inner[start:i]); err != nil {
					return err
				}
				start = i + 1
			}
		}
	}
	if inStr || parenDepth != 0 {
		return fmt.Errorf("gjson path contains unclosed query or string")
	}
	return evalPart(inner[start:])
}

func splitMultipathAlias(part string) (key, path string, ok bool) {
	inStr := false
	parenDepth := 0
	for i := 0; i < len(part); i++ {
		c := part[i]
		if c == '\\' {
			i++
			continue
		}
		if inStr {
			if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			if parenDepth > 0 {
				inStr = true
			}
		case '(':
			if i > 0 && part[i-1] == '#' {
				parenDepth++
			}
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
		case ':':
			if parenDepth == 0 {
				return part[:i], part[i+1:], true
			}
		}
	}
	return "", "", false
}

// estimatePrettyJSONExceeds estimates the byte size of pretty-printing jsonStr
// in O(N) with zero allocations, stopping immediately once total > maxBytes.
func estimatePrettyJSONExceeds(jsonStr string, indentWidth, maxBytes int) bool {
	if indentWidth < 2 {
		indentWidth = 2
	}
	depth := 0
	inStr := false
	est := len(jsonStr)
	if est > maxBytes {
		return true
	}
	for i := 0; i < len(jsonStr); i++ {
		c := jsonStr[i]
		if inStr {
			if c == '\\' {
				i++
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{', '[':
			depth++
			delta := 1 + depth*indentWidth
			if delta > maxBytes-est {
				return true
			}
			est += delta
		case ',':
			delta := 1 + depth*indentWidth
			if delta > maxBytes-est {
				return true
			}
			est += delta
		case '}', ']':
			if depth > 0 {
				depth--
			}
			delta := 1 + depth*indentWidth
			if delta > maxBytes-est {
				return true
			}
			est += delta
		}
	}
	return false
}

// estimateGroupJSONExceeds estimates @group transposition output size across
// any nested object in jsonStr without allocating the transposed JSON string.
func estimateGroupJSONExceeds(jsonStr string, maxBytes int) bool {
	return estimateGroupNodeExceeds(gjson.Parse(jsonStr), maxBytes, 0)
}

func estimateGroupNodeExceeds(node gjson.Result, maxBytes, depth int) bool {
	if depth > maxJSONNestingDepth {
		return true
	}
	if node.IsArray() {
		exceeded := false
		node.ForEach(func(_, elem gjson.Result) bool {
			if elem.Type == gjson.JSON && estimateGroupNodeExceeds(elem, maxBytes, depth+1) {
				exceeded = true
				return false
			}
			return true
		})
		return exceeded
	}
	if !node.IsObject() {
		return false
	}
	est := 2
	exceeded := false
	node.ForEach(func(key, val gjson.Result) bool {
		if val.IsArray() {
			keyBytes := len(key.Raw) + 4
			val.ForEach(func(_, elem gjson.Result) bool {
				delta := keyBytes + len(elem.Raw)
				if delta > maxBytes-est {
					exceeded = true
					return false
				}
				est += delta
				if elem.Type == gjson.JSON && estimateGroupNodeExceeds(elem, maxBytes, depth+1) {
					exceeded = true
					return false
				}
				return true
			})
		} else if val.IsObject() {
			if estimateGroupNodeExceeds(val, maxBytes, depth+1) {
				exceeded = true
				return false
			}
		}
		return !exceeded
	})
	return exceeded
}

func gjsonGetBounded(jsonStr, jpath string) (gjson.Result, bool, error) {
	if len(jsonStr) > maxJSONInputBytes {
		return gjson.Result{}, false, fmt.Errorf("gjson input exceeds max size %d bytes", maxJSONInputBytes)
	}
	if jsonExceedsDepth(jsonStr, maxJSONNestingDepth) {
		return gjson.Result{}, false, nil
	}
	if err := validateGJSONPath(jsonStr, jpath); err != nil {
		return gjson.Result{}, false, err
	}
	res := gjson.Get(jsonStr, jpath)
	if !res.Exists() || !gjson.Valid(jsonStr) {
		return gjson.Result{}, false, nil
	}
	if len(res.Raw) > maxJSONInputBytes {
		return gjson.Result{}, false, fmt.Errorf("gjson result exceeds max size %d bytes", maxJSONInputBytes)
	}
	if res.Type == gjson.JSON {
		if jsonExceedsDepth(res.Raw, maxJSONNestingDepth) {
			return gjson.Result{}, false, nil
		}
	}
	return res, true, nil
}

var FnGJSONDesc = runtimev2.FnDesc{
	Name: "gjson",
	Desc: "GJSON provides a fast and easy way to get values from a JSON document.",
	Params: []*runtimev2.Param{
		{
			Name: "input",
			Desc: "JSON format string to parse.",
			Typs: []ast.DType{ast.String},
		},
		{
			Name: "json_path",
			Desc: "JSON path.",
			Typs: []ast.DType{ast.String},
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "Parsed result.",
			Typs: ast.AllTyp(),
		},
		{
			Desc: "Parsed status.",
			Typs: []ast.DType{ast.Bool},
		},
	},
}

func FnGJSONCheck(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, funcExpr, FnGJSONDesc.Params)
}

func FnGJSON(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	jsonStr, err := runtimev2.GetParamString(ctx, funcExpr, FnGJSONDesc.Params, 0)
	if err != nil {
		return err
	}

	jpath, err := runtimev2.GetParamString(ctx, funcExpr, FnGJSONDesc.Params, 1)
	if err != nil {
		return err
	}

	res, ok, capErr := gjsonGetBounded(jsonStr, jpath)
	if capErr != nil {
		return runtimev2.NewRunError(ctx, capErr.Error(), funcExpr.NamePos)
	}
	if !ok {
		ctx.Regs.ReturnAppend(runtimev2.V{T: ast.Nil}, runtimev2.V{V: false, T: ast.Bool})
		return nil
	}

	var v runtimev2.V
	switch res.Type {
	case gjson.Number:
		v.V = res.Float()
		v.T = ast.Float
	case gjson.True, gjson.False:
		v.V = res.Bool()
		v.T = ast.Bool
	case gjson.Null:
		v.V = nil
		v.T = ast.Nil
	case gjson.String:
		v.V = res.String()
		v.T = ast.String
	case gjson.JSON:
		if res.IsObject() {
			if m, ok := res.Value().(map[string]any); ok {
				v.V = m
				v.T = ast.Map
			} else {
				ctx.Regs.ReturnAppend(runtimev2.V{T: ast.Nil}, runtimev2.V{V: false, T: ast.Bool})
				return nil
			}
		} else {
			if l, ok := res.Value().([]any); ok {
				v.V = l
				v.T = ast.List
			} else {
				ctx.Regs.ReturnAppend(runtimev2.V{T: ast.Nil}, runtimev2.V{V: false, T: ast.Bool})
				return nil
			}
		}
	default:
		ctx.Regs.ReturnAppend(
			runtimev2.V{T: ast.Nil},
			runtimev2.V{V: false, T: ast.Bool},
		)
		return nil
	}

	ctx.Regs.ReturnAppend(
		v,
		runtimev2.V{V: true, T: ast.Bool},
	)
	return nil
}
