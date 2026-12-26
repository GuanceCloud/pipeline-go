// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package funcs

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"reflect"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// maxFmtSpecifierWidth caps any single printf/strfmt width or precision
	// specifier (both literal and dynamic `*`).
	maxFmtSpecifierWidth = 1 << 20 // 1 MiB

	// maxFmtOutputBytes caps total formatted output bytes for printf/strfmt
	// and container validation budgets for trigger/http_request.
	maxFmtOutputBytes = 16 << 20 // 16 MiB

	// maxJSONInputBytes caps JSON input/result bytes for load_json and gjson.
	maxJSONInputBytes = 16 << 20 // 16 MiB

	// maxJSONNestingDepth matches vm.maxContainerDepth so Legacy and VM enforce
	// identical container nesting limits without quadratic gjson.Value recursion.
	maxJSONNestingDepth = 256

	// maxDumpJSONIndentBytes caps dump_json indentation string length.
	maxDumpJSONIndentBytes = 1024

	// maxDumpJSONOutputBytes caps dump_json output size.
	maxDumpJSONOutputBytes = 16 << 20 // 16 MiB

	// maxContainerInspectDepth caps recursive container traversal depth.
	maxContainerInspectDepth = 512
)

var errLimitedBufferExceeded = errors.New("output limit exceeded")

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (w *limitedBuffer) Write(p []byte) (int, error) {
	if len(p) > w.limit-w.buf.Len() {
		return 0, errLimitedBufferExceeded
	}
	return w.buf.Write(p)
}

type containerPtr struct {
	ptr    uintptr
	length int
	isMap  bool
}

type containerMemoKey struct {
	ptr    uintptr
	length int
	depth  int
	isMap  bool
}

func int64DecimalLen(n int64) int {
	if n == 0 {
		return 1
	}
	sign := 0
	var u uint64
	if n < 0 {
		sign = 1
		u = uint64(-n)
	} else {
		u = uint64(n)
	}
	digits := 0
	for u > 0 {
		u /= 10
		digits++
	}
	return sign + digits
}

func int64BinaryLen(n int64) int {
	if n == 0 {
		return 1
	}
	if n < 0 {
		return 1 + bits.Len64(uint64(-n))
	}
	return bits.Len64(uint64(n))
}

func float64JSONLen(f float64) int {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 4
	}
	var buf [32]byte
	return len(strconv.AppendFloat(buf[:0], f, 'g', -1, 64))
}

// float64FixedLen returns the exact byte length of fmt %f/%F formatting for f.
func float64FixedLen(f float64, prec int, precPresent, alwaysSign bool) int {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 4
	}
	sign := 0
	if math.Signbit(f) || alwaysSign {
		sign = 1
	}
	abs := math.Abs(f)
	intDigits := 1
	if abs >= 1 {
		intDigits = int(math.Floor(math.Log10(abs))) + 1
	}
	effPrec := 6
	if precPresent {
		effPrec = prec
	}
	if effPrec == 0 {
		return sign + intDigits
	}
	return sign + intDigits + 1 + effPrec
}

// jsonStringLenBounded returns the exact JSON-encoded byte length of s (including
// quotes and HTML/control/UTF-8 escaping), aborting early once total > limit.
func jsonStringLenBounded(s string, limit int) int {
	if len(s)+2 > limit {
		return limit + 1
	}
	total := 2
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b >= 0x20 && b < 0x7f && b != '"' && b != '\\' && b != '<' && b != '>' && b != '&' {
				total++
			} else {
				switch b {
				case '"', '\\', '\b', '\f', '\n', '\r', '\t':
					total += 2
				default:
					// Control chars (0x00..0x1f), '<', '>', '&' escape as \u00XX.
					total += 6
				}
			}
			i++
		} else {
			r, size := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && size == 1 {
				total += 3 // replacement character U+FFFD
			} else if r == '\u2028' || r == '\u2029' {
				total += 6 // \u2028 / \u2029
			} else {
				total += size
			}
			i += size
		}
		if total > limit {
			return limit + 1
		}
	}
	return total
}

// inspectContainerSize checks whether v contains a reference cycle, non-JSON
// float values (NaN/Inf), or exceeds maxBytes when serialized as JSON
// (goSyntax=false) or Go %#v syntax (goSyntax=true).
// Shared non-cyclic DAG aliases are memoized so exponential DAGs (2^k doublings)
// are rejected in O(unique nodes) with negligible allocations.
func inspectContainerSize(v any, maxBytes, indentLen int, goSyntax bool) (size int, cyclic, exceedsBudget, nonJSON bool) {
	inStack := make(map[containerPtr]bool, 4)
	memo := make(map[containerMemoKey]int, 4)
	estBytes := 0
	cyclic, exceedsBudget = inspectContainerRec(v, 0, maxBytes, indentLen, goSyntax, &estBytes, &nonJSON, inStack, memo)
	return estBytes, cyclic, exceedsBudget, nonJSON
}

func inspectContainerRec(v any, depth, maxBytes, indentLen int, goSyntax bool, estBytes *int, nonJSON *bool, inStack map[containerPtr]bool, memo map[containerMemoKey]int) (cyclic, exceedsBudget bool) {
	switch x := v.(type) {
	case nil:
		delta := 4
		if goSyntax {
			delta = 5
		}
		if delta > maxBytes-*estBytes {
			return false, true
		}
		*estBytes += delta
		return false, false
	case bool:
		delta := 4
		if !x {
			delta = 5
		}
		if delta > maxBytes-*estBytes {
			return false, true
		}
		*estBytes += delta
		return false, false
	case int:
		delta := int64DecimalLen(int64(x))
		if delta > maxBytes-*estBytes {
			return false, true
		}
		*estBytes += delta
		return false, false
	case int64:
		delta := int64DecimalLen(x)
		if delta > maxBytes-*estBytes {
			return false, true
		}
		*estBytes += delta
		return false, false
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			*nonJSON = true
		}
		delta := float64JSONLen(x)
		if delta > maxBytes-*estBytes {
			return false, true
		}
		*estBytes += delta
		return false, false
	case string:
		rem := maxBytes - *estBytes
		var delta int
		if goSyntax {
			delta = quotedLenBounded(x, false, rem)
		} else {
			delta = jsonStringLenBounded(x, rem)
		}
		if delta > rem {
			return false, true
		}
		*estBytes += delta
		return false, false
	case []any:
		overhead := 2
		if goSyntax {
			overhead = 16 // []interface {}{}
		}
		if len(x) == 0 {
			if overhead > maxBytes-*estBytes {
				return false, true
			}
			*estBytes += overhead
			return false, false
		}
		if depth >= maxContainerInspectDepth {
			return false, true
		}
		key := containerPtr{ptr: reflect.ValueOf(x).Pointer(), length: len(x), isMap: false}
		memoDepth := 0
		if indentLen > 0 {
			memoDepth = depth
		}
		mKey := containerMemoKey{ptr: key.ptr, length: key.length, depth: memoDepth, isMap: false}
		if key.ptr != 0 {
			if inStack[key] {
				return true, false
			}
			if cached, ok := memo[mKey]; ok {
				if cached > maxBytes-*estBytes {
					return false, true
				}
				*estBytes += cached
				return false, false
			}
			inStack[key] = true
			defer delete(inStack, key)
		}
		startBytes := *estBytes
		if overhead > maxBytes-*estBytes {
			return false, true
		}
		*estBytes += overhead
		perElem := 1 // comma
		if indentLen > 0 {
			perElem += 1 + (depth+1)*indentLen
		}
		if len(x) > (maxBytes-*estBytes)/perElem {
			return false, true
		}
		*estBytes += len(x) * perElem
		for _, elem := range x {
			c, ex := inspectContainerRec(elem, depth+1, maxBytes, indentLen, goSyntax, estBytes, nonJSON, inStack, memo)
			if c || ex {
				return c, ex
			}
		}
		if key.ptr != 0 {
			memo[mKey] = *estBytes - startBytes
		}
		return false, false
	case map[string]any:
		overhead := 2
		if goSyntax {
			overhead = 25 // map[string]interface {}{}
		}
		if len(x) == 0 {
			if overhead > maxBytes-*estBytes {
				return false, true
			}
			*estBytes += overhead
			return false, false
		}
		if depth >= maxContainerInspectDepth {
			return false, true
		}
		key := containerPtr{ptr: reflect.ValueOf(x).Pointer(), isMap: true}
		memoDepth := 0
		if indentLen > 0 {
			memoDepth = depth
		}
		mKey := containerMemoKey{ptr: key.ptr, depth: memoDepth, isMap: true}
		if key.ptr != 0 {
			if inStack[key] {
				return true, false
			}
			if cached, ok := memo[mKey]; ok {
				if cached > maxBytes-*estBytes {
					return false, true
				}
				*estBytes += cached
				return false, false
			}
			inStack[key] = true
			defer delete(inStack, key)
		}
		startBytes := *estBytes
		if overhead > maxBytes-*estBytes {
			return false, true
		}
		*estBytes += overhead
		perEntry := 2 // ':' and ','
		if indentLen > 0 {
			perEntry += 1 + (depth+1)*indentLen
		}
		if len(x) > (maxBytes-*estBytes)/perEntry {
			return false, true
		}
		*estBytes += len(x) * perEntry
		for k, elem := range x {
			rem := maxBytes - *estBytes
			var kLen int
			if goSyntax {
				kLen = quotedLenBounded(k, false, rem)
			} else {
				kLen = jsonStringLenBounded(k, rem)
			}
			if kLen > rem {
				return false, true
			}
			*estBytes += kLen
			c, ex := inspectContainerRec(elem, depth+1, maxBytes, indentLen, goSyntax, estBytes, nonJSON, inStack, memo)
			if c || ex {
				return c, ex
			}
		}
		if key.ptr != 0 {
			memo[mKey] = *estBytes - startBytes
		}
		return false, false
	default:
		if 8 > maxBytes-*estBytes {
			return false, true
		}
		*estBytes += 8
		return false, false
	}
}

// validateContainer rejects both reference cycles and containers whose expanded
// serialization would exceed maxBytes (such as exponential DAGs).
func validateContainer(label string, v any, maxBytes, indentLen int) error {
	_, cyclic, exceeds, _ := inspectContainerSize(v, maxBytes, indentLen, false)
	if cyclic {
		return fmt.Errorf("%s contains cyclic container", label)
	}
	if exceeds {
		return fmt.Errorf("%s exceeds max size %d bytes", label, maxBytes)
	}
	return nil
}

// jsonExceedsDepth checks in O(N) with zero allocations whether s has JSON
// object/array nesting deeper than maxDepth, ignoring brackets inside strings.
func jsonExceedsDepth(s string, maxDepth int) bool {
	depth := 0
	inString := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inString {
			if c == '\\' {
				i++
			} else if c == '"' {
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{', '[':
			depth++
			if depth > maxDepth {
				return true
			}
		case '}', ']':
			if depth > 0 {
				depth--
			}
		}
	}
	return false
}

// scanFmtArgUsage validates all literal and dynamic width/precision limits and
// records which argument indices are actually consumed by format (including
// EXTRA arguments when not reordered), so unreferenced container args are never
// marshaled.
func scanFmtArgUsage(fnName, format string, args []any) ([]bool, error) {
	end := len(format)
	argNum := 0
	reordered := false
	var used []bool
	if len(args) > 0 {
		used = make([]bool, len(args))
	}

	for i := 0; i < end; {
		for i < end && format[i] != '%' {
			i++
		}
		if i >= end {
			break
		}
		i++
		if i < end && format[i] == '%' {
			i++
			continue
		}

		goodArgNum := true
		afterIndex := false

		for ; i < end; i++ {
			switch format[i] {
			case '#', '+', '0', '-', ' ':
			default:
				goto flagsDone
			}
		}
	flagsDone:

		argNum, i, afterIndex = fmtArgNumber(argNum, format, i, len(args), &reordered, &goodArgNum)

		if i < end && format[i] == '*' {
			i++
			n, isInt, nextArg := int64FromFmtArg(args, argNum)
			argNum = nextArg
			if isInt && (n < -int64(maxFmtSpecifierWidth) || n > int64(maxFmtSpecifierWidth)) {
				return nil, fmt.Errorf("%s format width exceeds max limit %d", fnName, maxFmtSpecifierWidth)
			}
			afterIndex = false
		} else {
			_, isNum, overflow, nexti := parseFmtNum(format, i, end)
			if overflow {
				return nil, fmt.Errorf("%s format width exceeds max limit %d", fnName, maxFmtSpecifierWidth)
			}
			i = nexti
			if afterIndex && isNum {
				goodArgNum = false
			}
		}

		if i+1 < end && format[i] == '.' {
			i++
			if afterIndex {
				goodArgNum = false
			}
			argNum, i, afterIndex = fmtArgNumber(argNum, format, i, len(args), &reordered, &goodArgNum)
			if i < end && format[i] == '*' {
				i++
				n, isInt, nextArg := int64FromFmtArg(args, argNum)
				argNum = nextArg
				if isInt && n > int64(maxFmtSpecifierWidth) {
					return nil, fmt.Errorf("%s format precision exceeds max limit %d", fnName, maxFmtSpecifierWidth)
				}
				afterIndex = false
			} else {
				_, _, overflow, nexti := parseFmtNum(format, i, end)
				if overflow {
					return nil, fmt.Errorf("%s format precision exceeds max limit %d", fnName, maxFmtSpecifierWidth)
				}
				i = nexti
			}
		}

		if !afterIndex {
			argNum, i, afterIndex = fmtArgNumber(argNum, format, i, len(args), &reordered, &goodArgNum)
		}
		if i >= end {
			break
		}

		verb, size := utf8.DecodeRuneInString(format[i:])
		i += size

		if verb != '%' && goodArgNum && argNum < len(args) {
			used[argNum] = true
			argNum++
		}
	}

	if !reordered && argNum < len(args) {
		for idx := argNum; idx < len(args); idx++ {
			used[idx] = true
		}
	}
	return used, nil
}

// convUsedFmtArgsBounded marshals only referenced container arguments under a
// shared cumulative maxBytes budget so unused or repeated container arguments
// cannot cause multi-hundred-MiB allocations prior to formatting.
func convUsedFmtArgsBounded(fnName string, args []any, used []bool, maxBytes int) ([]any, error) {
	// Pre-flight pass: verify all referenced containers are acyclic and fit
	// within the shared cumulative budget BEFORE calling json.Marshal.
	remaining := maxBytes
	hasContainer := false
	var skipMarshal []bool
	for i := range args {
		switch v := args[i].(type) {
		case map[string]any, []any:
			hasContainer = true
			if i >= len(used) || !used[i] {
				continue
			}
			sz, cyclic, exceeds, nonJSON := inspectContainerSize(v, remaining, 0, false)
			if cyclic {
				return nil, fmt.Errorf("%s argument contains cyclic container", fnName)
			}
			if exceeds || sz > remaining {
				return nil, fmt.Errorf("%s output exceeds max size %d bytes", fnName, maxBytes)
			}
			if nonJSON {
				if skipMarshal == nil {
					skipMarshal = make([]bool, len(args))
				}
				skipMarshal[i] = true
			}
			remaining -= sz
		}
	}
	if !hasContainer {
		return args, nil
	}

	newArgs := make([]any, len(args))
	copy(newArgs, args)
	remaining = maxBytes
	var marshaledCache map[containerPtr]string

	for i := range args {
		switch v := args[i].(type) {
		case map[string]any, []any:
			if i >= len(used) || !used[i] {
				// Unreferenced container: substitute nil so fmt.Sprintf never touches it.
				newArgs[i] = nil
				continue
			}
			if skipMarshal != nil && skipMarshal[i] {
				// Contains NaN/Inf: json.Marshal is guaranteed to fail, so skip
				// allocating an intermediate buffer and keep the raw container.
				continue
			}
			var key containerPtr
			switch c := v.(type) {
			case map[string]any:
				if len(c) > 0 {
					key = containerPtr{ptr: reflect.ValueOf(c).Pointer(), isMap: true}
				}
			case []any:
				if len(c) > 0 {
					key = containerPtr{ptr: reflect.ValueOf(c).Pointer(), length: len(c), isMap: false}
				}
			}
			if key.ptr != 0 && marshaledCache != nil {
				if cached, ok := marshaledCache[key]; ok {
					if len(cached) > remaining {
						return nil, fmt.Errorf("%s output exceeds max size %d bytes", fnName, maxBytes)
					}
					remaining -= len(cached)
					newArgs[i] = cached
					continue
				}
			}
			if val, err := json.Marshal(v); err == nil {
				if len(val) > remaining {
					return nil, fmt.Errorf("%s output exceeds max size %d bytes", fnName, maxBytes)
				}
				remaining -= len(val)
				s := string(val)
				newArgs[i] = s
				if key.ptr != 0 {
					if marshaledCache == nil {
						marshaledCache = make(map[containerPtr]string, 4)
					}
					marshaledCache[key] = s
				}
			}
		}
	}
	return newArgs, nil
}

func boundedFormat(fnName, format string, args []any) (string, error) {
	if len(args) == 0 && !strings.Contains(format, "%") {
		if len(format) > maxFmtOutputBytes {
			return "", fmt.Errorf("%s output exceeds max size %d bytes", fnName, maxFmtOutputBytes)
		}
		return format, nil
	}

	used, err := scanFmtArgUsage(fnName, format, args)
	if err != nil {
		return "", err
	}

	convArgs, err := convUsedFmtArgsBounded(fnName, args, used, maxFmtOutputBytes)
	if err != nil {
		return "", err
	}

	if err := validateFmtSpec(fnName, format, convArgs); err != nil {
		return "", err
	}

	out := fmt.Sprintf(format, convArgs...)
	if len(out) > maxFmtOutputBytes {
		return "", fmt.Errorf("%s output exceeds max size %d bytes", fnName, maxFmtOutputBytes)
	}
	return out, nil
}

func addFmtBudget(est *int, delta int, fnName string) error {
	if delta < 0 || delta > maxFmtOutputBytes-*est {
		return fmt.Errorf("%s output exceeds max size %d bytes", fnName, maxFmtOutputBytes)
	}
	*est += delta
	return nil
}

func parseFmtNum(s string, start, end int) (num int, isNum, overflow bool, newi int) {
	newi = start
	for newi < end && s[newi] >= '0' && s[newi] <= '9' {
		isNum = true
		if !overflow {
			d := int(s[newi] - '0')
			if num > (maxFmtSpecifierWidth-d)/10 {
				overflow = true
			} else {
				num = num*10 + d
			}
		}
		newi++
	}
	return num, isNum, overflow, newi
}

func parseFmtArgNumber(format string) (index, wid int, ok bool) {
	if len(format) < 3 {
		return 0, 1, false
	}
	for i := 1; i < len(format); i++ {
		if format[i] == ']' {
			num, isNum, overflow, newi := parseFmtNum(format, 1, i)
			if !isNum || overflow || newi != i || num <= 0 {
				return 0, i + 1, false
			}
			return num - 1, i + 1, true
		}
	}
	return 0, 1, false
}

func fmtArgNumber(argNum int, format string, i, numArgs int, reordered, goodArgNum *bool) (newArgNum, newi int, found bool) {
	if len(format) <= i || format[i] != '[' {
		return argNum, i, false
	}
	*reordered = true
	index, wid, ok := parseFmtArgNumber(format[i:])
	if ok && 0 <= index && index < numArgs {
		return index, i + wid, true
	}
	*goodArgNum = false
	return argNum, i + wid, ok
}

func int64FromFmtArg(a []any, argNum int) (val int64, isInt bool, newArgNum int) {
	newArgNum = argNum
	if argNum >= len(a) {
		return 0, false, newArgNum
	}
	newArgNum = argNum + 1
	switch n := a[argNum].(type) {
	case int64:
		return n, true, newArgNum
	case int:
		return int64(n), true, newArgNum
	case int32:
		return int64(n), true, newArgNum
	case int16:
		return int64(n), true, newArgNum
	case int8:
		return int64(n), true, newArgNum
	case uint:
		if uint64(n) <= uint64(maxFmtSpecifierWidth) {
			return int64(n), true, newArgNum
		}
		return int64(maxFmtSpecifierWidth) + 1, true, newArgNum
	case uint64:
		if n <= uint64(maxFmtSpecifierWidth) {
			return int64(n), true, newArgNum
		}
		return int64(maxFmtSpecifierWidth) + 1, true, newArgNum
	case uint32:
		return int64(n), true, newArgNum
	case uint16:
		return int64(n), true, newArgNum
	case uint8:
		return int64(n), true, newArgNum
	default:
		return 0, false, newArgNum
	}
}

func quotedLenBounded(s string, asciiOnly bool, limit int) int {
	if len(s)+2 > limit {
		return limit + 1
	}
	total := 2 // surrounding quotes
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b >= 0x20 && b < 0x7f && b != '"' && b != '\\' {
				total++
			} else {
				switch b {
				case '\a', '\b', '\f', '\n', '\r', '\t', '\v', '\\', '"':
					total += 2
				default:
					total += 4 // \xXX
				}
			}
			i++
		} else {
			r, size := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && size == 1 {
				total += 4 // \xXX
			} else if !asciiOnly && unicode.IsPrint(r) {
				total += size
			} else if r < 0x100 {
				total += 4 // \xXX
			} else if r <= 0xffff {
				total += 6 // \uXXXX
			} else {
				total += 10 // \UXXXXXXXX
			}
			i += size
		}
		if total > limit {
			return limit + 1
		}
	}
	return total
}

func estimateScalarFmtLen(arg any, verb rune, prec int, precPresent, sharp, plus, space bool) int {
	switch v := arg.(type) {
	case float64:
		switch verb {
		case 'f', 'F':
			return float64FixedLen(v, prec, precPresent, plus || space)
		case 'e', 'E':
			effPrec := 6
			if precPresent {
				effPrec = prec
			}
			return 8 + effPrec
		case 'g', 'G':
			if precPresent && prec > 16 {
				return prec + 8
			}
			return float64JSONLen(v)
		case 'b', 'x', 'X':
			effPrec := 0
			if precPresent {
				effPrec = prec
			}
			return 24 + effPrec
		case 'v':
			if precPresent && prec > 16 {
				return prec + 8
			}
			return float64JSONLen(v)
		case 'T':
			return 7 // float64
		default:
			return 12 + float64JSONLen(v) // %!d(float64=...)
		}
	case int64:
		return estimateIntFmtLen(v, verb, prec, precPresent, sharp, plus || space)
	case int:
		return estimateIntFmtLen(int64(v), verb, prec, precPresent, sharp, plus || space)
	case bool:
		switch verb {
		case 't', 'v':
			if v {
				return 4
			}
			return 5
		case 'T':
			return 4 // bool
		default:
			return 15 // %!d(bool=false)
		}
	case nil:
		switch verb {
		case 'v', 'T':
			return 5 // <nil>
		default:
			return 10 // %!d(<nil>)
		}
	default:
		if verb == 'T' {
			return 24
		}
		if verb == 'p' {
			return 18
		}
		return 16
	}
}

func estimateIntFmtLen(n int64, verb rune, prec int, precPresent, sharp, alwaysSign bool) int {
	est := 0
	switch verb {
	case 'b':
		est = int64BinaryLen(n)
		if sharp {
			est += 2
		}
	case 'd', 'v':
		est = int64DecimalLen(n)
		if alwaysSign && n >= 0 {
			est++
		}
	case 'o', 'O':
		est = 24
	case 'x', 'X':
		est = 19
	case 'U':
		est = 14
	case 'q':
		est = 12
	case 'c':
		est = 4
	case 'T':
		return 5 // int64
	default:
		return 12 + int64DecimalLen(n) // %!s(int64=...)
	}
	if precPresent && (verb == 'b' || verb == 'd' || verb == 'v' || verb == 'o' || verb == 'O' || verb == 'x' || verb == 'X') && prec > est {
		est = prec
	}
	return est
}

func estimateStringFmtLen(s string, verb rune, wid, prec int, precPresent, sharp, plus, space bool, rem int) (int, bool) {
	var argEst int
	switch verb {
	case 'T':
		argEst = 6 // "string"
	case 's':
		argEst = len(s)
		if precPresent && prec < argEst {
			argEst = prec
		}
	case 'v':
		if sharp {
			argEst = quotedLenBounded(s, false, rem)
		} else {
			argEst = len(s)
		}
	case 'q':
		trunc := s
		if precPresent {
			if prec == 0 {
				trunc = ""
			} else if len(trunc) > prec*utf8.UTFMax {
				count := 0
				for idx := range trunc {
					if count == prec {
						trunc = trunc[:idx]
						break
					}
					count++
				}
			}
		}
		if sharp && !plus && strconv.CanBackquote(trunc) {
			argEst = len(trunc) + 2
		} else {
			argEst = quotedLenBounded(trunc, plus, rem)
		}
	case 'x', 'X':
		n := len(s)
		if precPresent && prec < n {
			n = prec
		}
		mult := 2
		extra := 0
		if sharp && space {
			mult = 5 // "0xXX " per byte
		} else if space {
			mult = 3 // "XX " per byte
		} else if sharp && n > 0 {
			extra = 2 // "0x" prefix
		}
		if extra > rem || n > (rem-extra)/mult {
			return 0, false
		}
		argEst = n*mult + extra
	default:
		// Bad verb on string (including %p) prints %!x(string=...).
		if len(s) > rem-12 {
			return 0, false
		}
		argEst = len(s) + 12
	}
	if wid > argEst {
		argEst = wid
	}
	if argEst > rem {
		return 0, false
	}
	return argEst, true
}

// estimateFmtContainerSize bounds the output size of Go fmt.Sprintf formatting
// a raw []any or map[string]any (fallback when json.Marshal failed, e.g., NaN/Inf).
// Go's fmt applies width, precision, and flags recursively to every leaf element
// and map key; memoization ensures exponential DAGs reject in O(unique nodes).
func estimateFmtContainerSize(v any, verb rune, wid, prec int, precPresent, sharp, plus, space bool, maxBytes int) (size int, cyclic, exceedsBudget bool) {
	inStack := make(map[containerPtr]bool, 4)
	memo := make(map[containerPtr]int, 4)
	estBytes := 0
	cyclic, exceedsBudget = estimateFmtContainerRec(v, 0, verb, wid, prec, precPresent, sharp, plus, space, maxBytes, &estBytes, inStack, memo)
	return estBytes, cyclic, exceedsBudget
}

func estimateFmtContainerRec(v any, depth int, verb rune, wid, prec int, precPresent, sharp, plus, space bool, maxBytes int, estBytes *int, inStack map[containerPtr]bool, memo map[containerPtr]int) (cyclic, exceedsBudget bool) {
	rem := maxBytes - *estBytes
	switch x := v.(type) {
	case string:
		delta, ok := estimateStringFmtLen(x, verb, wid, prec, precPresent, sharp, plus, space, rem)
		if !ok {
			return false, true
		}
		*estBytes += delta
		return false, false
	case []any:
		overhead := 2 // []
		sepLen := 1   // ' '
		if sharp && verb == 'v' {
			overhead = 16 // []interface {}{}
			sepLen = 2    // ", "
		}
		if len(x) == 0 {
			if overhead > rem {
				return false, true
			}
			*estBytes += overhead
			return false, false
		}
		if depth >= maxContainerInspectDepth {
			return false, true
		}
		key := containerPtr{ptr: reflect.ValueOf(x).Pointer(), length: len(x), isMap: false}
		if key.ptr != 0 {
			if inStack[key] {
				return true, false
			}
			if cached, ok := memo[key]; ok {
				if cached > rem {
					return false, true
				}
				*estBytes += cached
				return false, false
			}
			inStack[key] = true
			defer delete(inStack, key)
		}
		startBytes := *estBytes
		if overhead > rem || (len(x)-1) > (rem-overhead)/sepLen {
			return false, true
		}
		*estBytes += overhead + (len(x)-1)*sepLen
		for _, elem := range x {
			c, ex := estimateFmtContainerRec(elem, depth+1, verb, wid, prec, precPresent, sharp, plus, space, maxBytes, estBytes, inStack, memo)
			if c || ex {
				return c, ex
			}
		}
		if key.ptr != 0 {
			memo[key] = *estBytes - startBytes
		}
		return false, false
	case map[string]any:
		overhead := 5 // map[]
		entrySep := 2 // ':' and ' '
		if sharp && verb == 'v' {
			overhead = 25 // map[string]interface {}{}
			entrySep = 3  // ':' and ", "
		}
		if len(x) == 0 {
			if overhead > rem {
				return false, true
			}
			*estBytes += overhead
			return false, false
		}
		if depth >= maxContainerInspectDepth {
			return false, true
		}
		key := containerPtr{ptr: reflect.ValueOf(x).Pointer(), isMap: true}
		if key.ptr != 0 {
			if inStack[key] {
				return true, false
			}
			if cached, ok := memo[key]; ok {
				if cached > rem {
					return false, true
				}
				*estBytes += cached
				return false, false
			}
			inStack[key] = true
			defer delete(inStack, key)
		}
		startBytes := *estBytes
		if overhead > rem || len(x) > (rem-overhead)/entrySep {
			return false, true
		}
		*estBytes += overhead + len(x)*entrySep
		for k, elem := range x {
			kEst, ok := estimateStringFmtLen(k, verb, wid, prec, precPresent, sharp, plus, space, maxBytes-*estBytes)
			if !ok {
				return false, true
			}
			*estBytes += kEst
			c, ex := estimateFmtContainerRec(elem, depth+1, verb, wid, prec, precPresent, sharp, plus, space, maxBytes, estBytes, inStack, memo)
			if c || ex {
				return c, ex
			}
		}
		if key.ptr != 0 {
			memo[key] = *estBytes - startBytes
		}
		return false, false
	default:
		leafEst := estimateScalarFmtLen(v, verb, prec, precPresent, sharp, plus, space)
		if wid > leafEst {
			leafEst = wid
		}
		if leafEst > rem {
			return false, true
		}
		*estBytes += leafEst
		return false, false
	}
}

// validateFmtSpec mirrors Go fmt.pp.doPrintf to reject giant literal/dynamic
// widths and precisions, cumulative width/precision bombs, argument-reuse
// amplification, %q/%x/%# x/%f expansion bombs, and oversized extra/missing
// outputs before fmt.Sprintf allocates memory.
func validateFmtSpec(fnName, format string, args []any) error {
	end := len(format)
	argNum := 0
	reordered := false
	estBytes := 0

	for i := 0; i < end; {
		lasti := i
		for i < end && format[i] != '%' {
			i++
		}
		if i > lasti {
			if err := addFmtBudget(&estBytes, i-lasti, fnName); err != nil {
				return err
			}
		}
		if i >= end {
			break
		}

		// Consume '%'.
		i++
		if i < end && format[i] == '%' {
			if err := addFmtBudget(&estBytes, 1, fnName); err != nil {
				return err
			}
			i++
			continue
		}

		goodArgNum := true
		afterIndex := false
		sharp := false
		plus := false
		space := false

		// Parse flags.
		for ; i < end; i++ {
			switch format[i] {
			case '#':
				sharp = true
			case '+':
				plus = true
			case ' ':
				space = true
			case '0', '-':
			default:
				goto flagsDone
			}
		}
	flagsDone:

		// Optional explicit argument index before width.
		argNum, i, afterIndex = fmtArgNumber(argNum, format, i, len(args), &reordered, &goodArgNum)

		// Optional width.
		wid := 0
		widPresent := false
		if i < end && format[i] == '*' {
			i++
			n, isInt, nextArg := int64FromFmtArg(args, argNum)
			argNum = nextArg
			if isInt {
				if n < -int64(maxFmtSpecifierWidth) || n > int64(maxFmtSpecifierWidth) {
					return fmt.Errorf("%s format width exceeds max limit %d", fnName, maxFmtSpecifierWidth)
				}
				if n < 0 {
					n = -n
				}
				wid = int(n)
				widPresent = true
			} else {
				if err := addFmtBudget(&estBytes, 12, fnName); err != nil { // %!(BADWIDTH)
					return err
				}
			}
			afterIndex = false
		} else {
			num, isNum, overflow, nexti := parseFmtNum(format, i, end)
			if overflow {
				return fmt.Errorf("%s format width exceeds max limit %d", fnName, maxFmtSpecifierWidth)
			}
			wid = num
			widPresent = isNum
			i = nexti
			if afterIndex && widPresent {
				goodArgNum = false
			}
		}

		// Optional precision.
		prec := 0
		precPresent := false
		if i+1 < end && format[i] == '.' {
			i++
			if afterIndex {
				goodArgNum = false
			}
			argNum, i, afterIndex = fmtArgNumber(argNum, format, i, len(args), &reordered, &goodArgNum)
			if i < end && format[i] == '*' {
				i++
				n, isInt, nextArg := int64FromFmtArg(args, argNum)
				argNum = nextArg
				if isInt {
					if n > int64(maxFmtSpecifierWidth) {
						return fmt.Errorf("%s format precision exceeds max limit %d", fnName, maxFmtSpecifierWidth)
					}
					if n >= 0 {
						prec = int(n)
						precPresent = true
					}
				} else {
					if err := addFmtBudget(&estBytes, 11, fnName); err != nil { // %!(BADPREC)
						return err
					}
				}
				afterIndex = false
			} else {
				num, isNum, overflow, nexti := parseFmtNum(format, i, end)
				if overflow {
					return fmt.Errorf("%s format precision exceeds max limit %d", fnName, maxFmtSpecifierWidth)
				}
				prec = num
				precPresent = true
				if !isNum {
					prec = 0
				}
				i = nexti
			}
		}

		if !afterIndex {
			argNum, i, afterIndex = fmtArgNumber(argNum, format, i, len(args), &reordered, &goodArgNum)
		}

		if i >= end {
			if err := addFmtBudget(&estBytes, 10, fnName); err != nil { // %!(NOVERB)
				return err
			}
			break
		}

		verb, size := utf8.DecodeRuneInString(format[i:])
		i += size

		switch {
		case verb == '%':
			if err := addFmtBudget(&estBytes, 1, fnName); err != nil {
				return err
			}
		case !goodArgNum:
			if err := addFmtBudget(&estBytes, 13, fnName); err != nil { // %!x(BADINDEX)
				return err
			}
		case argNum >= len(args):
			if err := addFmtBudget(&estBytes, 12, fnName); err != nil { // %!x(MISSING)
				return err
			}
		default:
			arg := args[argNum]
			argNum++

			verbEst := wid
			if s, ok := arg.(string); ok {
				argEst, within := estimateStringFmtLen(s, verb, wid, prec, precPresent, sharp, plus, space, maxFmtOutputBytes-estBytes)
				if !within {
					return fmt.Errorf("%s output exceeds max size %d bytes", fnName, maxFmtOutputBytes)
				}
				verbEst = argEst
			} else {
				switch arg.(type) {
				case map[string]any, []any:
					// Fallback container when json.Marshal failed (e.g., NaN/Inf).
					// Go fmt propagates verb, width, precision, and flags to every
					// leaf element and map key.
					if verb == 'T' {
						if 24 > verbEst {
							verbEst = 24
						}
					} else if verb == 'p' {
						if 18 > verbEst {
							verbEst = 18
						}
					} else {
						sz, cyc, ex := estimateFmtContainerSize(arg, verb, wid, prec, precPresent, sharp, plus, space, maxFmtOutputBytes-estBytes)
						if cyc {
							return fmt.Errorf("%s argument contains cyclic container", fnName)
						}
						if ex {
							return fmt.Errorf("%s output exceeds max size %d bytes", fnName, maxFmtOutputBytes)
						}
						if sz > verbEst {
							verbEst = sz
						}
					}
				default:
					argEst := estimateScalarFmtLen(arg, verb, prec, precPresent, sharp, plus, space)
					if argEst > verbEst {
						verbEst = argEst
					}
				}
			}

			if err := addFmtBudget(&estBytes, verbEst, fnName); err != nil {
				return err
			}
		}
	}

	// Account for %!(EXTRA ...) when unconsumed arguments remain.
	if !reordered && argNum < len(args) {
		if err := addFmtBudget(&estBytes, 10, fnName); err != nil {
			return err
		}
		for _, extra := range args[argNum:] {
			var delta int
			switch ex := extra.(type) {
			case string:
				if len(ex) > maxFmtOutputBytes-estBytes-10 {
					return fmt.Errorf("%s output exceeds max size %d bytes", fnName, maxFmtOutputBytes)
				}
				delta = len(ex) + 10
			case map[string]any, []any:
				sz, cyc, over := estimateFmtContainerSize(ex, 'v', 0, 0, false, false, false, false, maxFmtOutputBytes-estBytes-26)
				if cyc {
					return fmt.Errorf("%s argument contains cyclic container", fnName)
				}
				if over {
					return fmt.Errorf("%s output exceeds max size %d bytes", fnName, maxFmtOutputBytes)
				}
				delta = sz + 26
			default:
				delta = estimateScalarFmtLen(ex, 'v', 0, false, false, false, false) + 10
			}
			if err := addFmtBudget(&estBytes, delta, fnName); err != nil {
				return err
			}
		}
	}

	return nil
}
