// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

const maxReplaceOutputBytes = 16 << 20 // 16 MiB output budget

type replaceLimitExceeded struct{}

// boundedReplaceAllString applies re.ReplaceAllString while rejecting outputs
// that would exceed maxReplaceOutputBytes before allocating an unbounded buffer.
func boundedReplaceAllString(re *regexp.Regexp, src, repl string) (string, bool) {
	// Fast path: pure deletion cannot grow src; 1-byte replacement on a
	// zero-width regex can at most produce 2*len(src)+1 bytes.
	if (len(repl) == 0 && len(src) <= maxReplaceOutputBytes) ||
		(len(repl) == 1 && len(src) <= (maxReplaceOutputBytes-1)/2) {
		return re.ReplaceAllString(src, repl), true
	}

	// Streaming literal-replacement path: avoids allocating a [][]int match
	// table (which can reach hundreds of MiB on zero-width patterns) while
	// preserving stdlib ReplaceAllString anchor and empty-match semantics.
	if !strings.Contains(repl, "$") {
		return boundedReplaceLiteralString(re, src, repl)
	}

	return boundedReplaceExpandString(re, src, repl)
}

func boundedReplaceLiteralString(re *regexp.Regexp, src, repl string) (out string, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, isLimit := r.(replaceLimitExceeded); isLimit {
				out = ""
				ok = false
				return
			}
			panic(r)
		}
	}()

	var totalRepl int
	res := re.ReplaceAllStringFunc(src, func(m string) string {
		if len(repl) > maxReplaceOutputBytes-totalRepl {
			panic(replaceLimitExceeded{})
		}
		totalRepl += len(repl)
		return repl
	})
	if len(res) > maxReplaceOutputBytes {
		return "", false
	}
	return res, true
}

func boundedReplaceExpandString(re *regexp.Regexp, src, repl string) (string, bool) {
	matches := re.FindAllStringSubmatchIndex(src, -1)
	if len(matches) == 0 {
		if len(src) > maxReplaceOutputBytes {
			return "", false
		}
		return src, true
	}
	dollarCount := strings.Count(repl, "$")
	var out strings.Builder
	var expanded []byte
	last := 0
	for _, loc := range matches {
		litLen := loc[0] - last
		if litLen > maxReplaceOutputBytes-out.Len() {
			return "", false
		}
		out.WriteString(src[last:loc[0]])
		// Match stdlib regexp.replaceAll: skip empty match immediately after a
		// previous match so patterns like `a*` don't double-replace.
		if loc[1] > last || loc[0] == 0 {
			remaining := maxReplaceOutputBytes - out.Len()
			matchLen := loc[1] - loc[0]
			// Guard against $0/$1 amplification bombs (e.g., 1000x "$0" on a 1 MiB match)
			// before calling stdlib ExpandString which allocates the full expansion.
			if dollarCount > 0 && matchLen > 0 && (len(repl) > remaining || dollarCount > (remaining-len(repl))/matchLen) {
				var ok bool
				expanded, ok = expandStringWithinLimit(re, expanded[:0], repl, src, loc, remaining)
				if !ok {
					return "", false
				}
			} else {
				expanded = re.ExpandString(expanded[:0], repl, src, loc)
				if len(expanded) > remaining {
					return "", false
				}
			}
			out.Write(expanded)
		}
		last = loc[1]
	}
	tailLen := len(src) - last
	if tailLen > maxReplaceOutputBytes-out.Len() {
		return "", false
	}
	out.WriteString(src[last:])
	return out.String(), true
}

// expandStringWithinLimit expands a single template match while enforcing maxBytes
// incrementally so `$0$0...` bombs cannot allocate huge temporary slices.
func expandStringWithinLimit(re *regexp.Regexp, dst []byte, template, src string, match []int, maxBytes int) ([]byte, bool) {
	base := len(dst)
	i := 0
	for i < len(template) {
		idx := strings.IndexByte(template[i:], '$')
		if idx < 0 {
			lit := template[i:]
			if len(lit) > maxBytes-(len(dst)-base) {
				return nil, false
			}
			dst = append(dst, lit...)
			break
		}
		if idx > 0 {
			lit := template[i : i+idx]
			if len(lit) > maxBytes-(len(dst)-base) {
				return nil, false
			}
			dst = append(dst, lit...)
		}
		i += idx
		if i+1 >= len(template) {
			if 1 > maxBytes-(len(dst)-base) {
				return nil, false
			}
			dst = append(dst, '$')
			break
		}
		if template[i+1] == '$' {
			if 1 > maxBytes-(len(dst)-base) {
				return nil, false
			}
			dst = append(dst, '$')
			i += 2
			continue
		}
		// Delegate single $ref extraction to a tiny slice when bounded; parse
		// $name / ${name} / $num token boundaries matching Go regexp.extract.
		end := i + 1
		if template[end] == '{' {
			closeIdx := strings.IndexByte(template[end+1:], '}')
			if closeIdx < 0 {
				if 1 > maxBytes-(len(dst)-base) {
					return nil, false
				}
				dst = append(dst, '$')
				i++
				continue
			}
			end = end + 1 + closeIdx + 1
		} else {
			for end < len(template) {
				c := template[end]
				if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' {
					end++
				} else {
					break
				}
			}
			if end == i+1 {
				if 1 > maxBytes-(len(dst)-base) {
					return nil, false
				}
				dst = append(dst, '$')
				i++
				continue
			}
		}
		// Single reference expansion can produce at most matchLen bytes.
		var one []byte
		one = re.ExpandString(one, template[i:end], src, match)
		if len(one) > maxBytes-(len(dst)-base) {
			return nil, false
		}
		dst = append(dst, one...)
		i = end
	}
	return dst, true
}

var FnReplaceDesc = runtimev2.FnDesc{
	Name: "replace",
	Desc: "Replaces text in a string.",
	Params: []*runtimev2.Param{
		{
			Name: "input",
			Desc: "The string to replace text in.",
			Typs: []ast.DType{ast.String},
		},
		{
			Name: "pattern",
			Desc: "Regular expression pattern.",
			Typs: []ast.DType{ast.String},
		},
		{
			Name: "replacement",
			Desc: "Replacement text to use.",
			Typs: []ast.DType{ast.String},
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "The string with text replaced.",
			Typs: []ast.DType{ast.String},
		},
		{
			Desc: "True if the pattern was found and replaced, false otherwise.",
			Typs: []ast.DType{ast.Bool},
		},
	},
}

func FnReplaceCheck(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, funcExpr, FnReplaceDesc.Params)
}

func FnReplace(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	val, err := runtimev2.GetParamString(ctx, funcExpr, FnReplaceDesc.Params, 0)
	if err != nil {
		return err
	}
	pattern, err := runtimev2.GetParamString(ctx, funcExpr, FnReplaceDesc.Params, 1)
	if err != nil {
		return err
	}
	replacement, err := runtimev2.GetParamString(ctx, funcExpr, FnReplaceDesc.Params, 2)
	if err != nil {
		return err
	}

	re, reErr := regexpCache.Get(pattern)
	if reErr != nil {
		ctx.Regs.ReturnAppend(
			runtimev2.V{V: val, T: ast.String},
			runtimev2.V{V: false, T: ast.Bool},
		)
		return nil
	}
	replaced, ok := boundedReplaceAllString(re, val, replacement)
	if !ok {
		return runtimev2.NewRunError(ctx, fmt.Sprintf("replace output exceeds max size %d bytes", maxReplaceOutputBytes), funcExpr.NamePos)
	}
	ctx.Regs.ReturnAppend(
		runtimev2.V{V: replaced, T: ast.String},
		runtimev2.V{V: true, T: ast.Bool},
	)
	return nil
}
