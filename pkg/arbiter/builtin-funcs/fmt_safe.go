// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package funcs

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// maxFmtSpecifierWidth caps any single printf/strfmt width or precision
	// specifier (both literal and dynamic `*`).
	maxFmtSpecifierWidth = 1 << 20 // 1 MiB

	// maxFmtOutputBytes caps total formatted output bytes for printf/strfmt.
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

type containerPtr struct {
	ptr   uintptr
	isMap bool
}

// inspectContainer checks whether v contains a reference cycle (which would
// stack-overflow fmt.Sprint / json.Marshal) or exceeds maxBytes when encoded
// as JSON with an optional indent length. Shared non-cyclic DAG aliases are
// allowed as long as their expanded size stays within maxBytes.
func inspectContainerSize(v any, maxBytes, indentLen int) (size int, cyclic, exceedsBudget bool) {
	inStack := make(map[containerPtr]bool, 4)
	estBytes := 0
	cyclic, exceedsBudget = inspectContainerRec(v, 0, maxBytes, indentLen, &estBytes, inStack)
	return estBytes, cyclic, exceedsBudget
}

func inspectContainer(v any, maxBytes, indentLen int) (cyclic, exceedsBudget bool) {
	_, cyclic, exceedsBudget = inspectContainerSize(v, maxBytes, indentLen)
	return cyclic, exceedsBudget
}

func inspectContainerRec(v any, depth, maxBytes, indentLen int, estBytes *int, inStack map[containerPtr]bool) (cyclic, exceedsBudget bool) {
	switch x := v.(type) {
	case nil:
		*estBytes += 4
		return false, *estBytes > maxBytes
	case bool:
		*estBytes += 4
		return false, *estBytes > maxBytes
	case int, int64, float64:
		*estBytes += 1
		return false, *estBytes > maxBytes
	case string:
		if len(x)+2 > maxBytes-*estBytes {
			return false, true
		}
		*estBytes += len(x) + 2
		return false, false
	case []any:
		if len(x) == 0 {
			*estBytes += 2
			return false, *estBytes > maxBytes
		}
		if depth >= maxContainerInspectDepth {
			return false, true
		}
		key := containerPtr{ptr: reflect.ValueOf(x).Pointer(), isMap: false}
		if key.ptr != 0 {
			if inStack[key] {
				return true, false
			}
			inStack[key] = true
			defer delete(inStack, key)
		}
		// Account for brackets + separators + indentation per element.
		perElem := 1
		if indentLen > 0 {
			perElem += 1 + (depth+1)*indentLen
		}
		if len(x) > (maxBytes-*estBytes)/perElem {
			return false, true
		}
		*estBytes += 2 + len(x)*perElem
		if *estBytes > maxBytes {
			return false, true
		}
		for _, elem := range x {
			c, ex := inspectContainerRec(elem, depth+1, maxBytes, indentLen, estBytes, inStack)
			if c || ex {
				return c, ex
			}
		}
		return false, false
	case map[string]any:
		if len(x) == 0 {
			*estBytes += 2
			return false, *estBytes > maxBytes
		}
		if depth >= maxContainerInspectDepth {
			return false, true
		}
		key := containerPtr{ptr: reflect.ValueOf(x).Pointer(), isMap: true}
		if key.ptr != 0 {
			if inStack[key] {
				return true, false
			}
			inStack[key] = true
			defer delete(inStack, key)
		}
		perEntry := 4 // `"k":` + comma
		if indentLen > 0 {
			perEntry += 1 + (depth+1)*indentLen
		}
		if len(x) > (maxBytes-*estBytes)/perEntry {
			return false, true
		}
		*estBytes += 2 + len(x)*perEntry
		if *estBytes > maxBytes {
			return false, true
		}
		for k, elem := range x {
			if len(k) > maxBytes-*estBytes {
				return false, true
			}
			*estBytes += len(k)
			c, ex := inspectContainerRec(elem, depth+1, maxBytes, indentLen, estBytes, inStack)
			if c || ex {
				return c, ex
			}
		}
		return false, false
	default:
		*estBytes += 4
		return false, *estBytes > maxBytes
	}
}

func containerHasCycle(v any) bool {
	cyclic, _ := inspectContainer(v, maxFmtOutputBytes, 0)
	return cyclic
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

func convFmtArgsBounded(fnName string, args []any, maxBytes int) ([]any, error) {
	var newArgs []any
	for i := range args {
		switch v := args[i].(type) {
		case map[string]any, []any:
			cyclic, exceeds := inspectContainer(v, maxBytes, 0)
			if cyclic {
				return nil, fmt.Errorf("%s argument contains cyclic container", fnName)
			}
			if exceeds {
				return nil, fmt.Errorf("%s output exceeds max size %d bytes", fnName, maxBytes)
			}
			if val, err := json.Marshal(v); err == nil {
				if len(val) > maxBytes {
					return nil, fmt.Errorf("%s output exceeds max size %d bytes", fnName, maxBytes)
				}
				if newArgs == nil {
					newArgs = make([]any, len(args))
					copy(newArgs, args)
				}
				newArgs[i] = string(val)
			}
		}
	}
	if newArgs == nil {
		return args, nil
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

	convArgs, err := convFmtArgsBounded(fnName, args, maxFmtOutputBytes)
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

// validateFmtSpec mirrors Go fmt.pp.doPrintf to reject giant literal/dynamic
// widths and precisions, cumulative width/precision bombs, argument-reuse
// amplification, %q/%x expansion bombs, and oversized extra/missing outputs
// before fmt.Sprintf allocates memory.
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

		// Parse flags.
		for ; i < end; i++ {
			switch format[i] {
			case '#':
				sharp = true
			case '+':
				plus = true
			case '0', '-', ' ':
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
				var argEst int
				switch verb {
				case 'T', 'p':
					argEst = 6
				case 's':
					argEst = len(s)
					if precPresent && prec < argEst {
						argEst = prec
					}
				case 'v':
					if sharp {
						argEst = quotedLenBounded(s, false, maxFmtOutputBytes-estBytes)
					} else {
						argEst = len(s)
					}
				case 'q':
					if precPresent {
						// %q truncates to at most prec runes (<= 4*prec bytes).
						trunc := s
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
						argEst = quotedLenBounded(trunc, plus, maxFmtOutputBytes-estBytes)
					} else {
						argEst = quotedLenBounded(s, plus, maxFmtOutputBytes-estBytes)
					}
				case 'x', 'X':
					n := len(s)
					if precPresent && prec < n {
						n = prec
					}
					if n > (maxFmtOutputBytes-estBytes)/2 {
						return fmt.Errorf("%s output exceeds max size %d bytes", fnName, maxFmtOutputBytes)
					}
					argEst = n * 2
				default:
					// Bad verb on string prints %!x(string=...).
					argEst = len(s) + 12
				}
				if argEst > verbEst {
					verbEst = argEst
				}
			} else {
				if precPresent && verb != 's' && verb != 'q' && verb != 'T' && verb != 't' && verb != 'c' && verb != 'p' {
					if prec > verbEst {
						verbEst = prec
					}
				}
				switch arg.(type) {
				case map[string]any, []any:
					// Fallback container when json.Marshal failed (e.g., NaN/Inf).
					// Account for its expanded size so repeated %[1]v cannot bypass the cap.
					if verb != 'T' && verb != 'p' {
						sz, cyc, ex := inspectContainerSize(arg, maxFmtOutputBytes-estBytes, 0)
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
				}
				if verbEst < 1 {
					verbEst = 1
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
			delta := 8
			switch ex := extra.(type) {
			case string:
				if len(ex) > maxFmtOutputBytes-estBytes-10 {
					return fmt.Errorf("%s output exceeds max size %d bytes", fnName, maxFmtOutputBytes)
				}
				delta = len(ex) + 10
			case map[string]any, []any:
				sz, cyc, over := inspectContainerSize(ex, maxFmtOutputBytes-estBytes-10, 0)
				if cyc {
					return fmt.Errorf("%s argument contains cyclic container", fnName)
				}
				if over {
					return fmt.Errorf("%s output exceeds max size %d bytes", fnName, maxFmtOutputBytes)
				}
				delta = sz + 10
			}
			if err := addFmtBudget(&estBytes, delta, fnName); err != nil {
				return err
			}
		}
	}

	return nil
}
