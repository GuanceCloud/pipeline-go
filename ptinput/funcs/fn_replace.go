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
		if loc[1] > last || loc[0] == 0 {
			remaining := maxReplaceOutputBytes - out.Len()
			matchLen := loc[1] - loc[0]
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
