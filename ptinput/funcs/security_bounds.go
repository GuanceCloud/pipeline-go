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
	"reflect"
	"regexp"
	"regexp/syntax"
	"strings"
	"sync"
	"unicode/utf8"
	"unsafe"

	"github.com/GuanceCloud/pipeline-go/internal/grokpatterns"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/mssola/user_agent"
	"github.com/tidwall/gjson"
)

const (
	// Shared security & anti-OOM limits enforced identically across Legacy AST
	// and Register VM Tier 1/Tier 2 Pipeline built-in functions.
	maxStrfmtOutputBytes      = 16 << 20 // 16 MiB
	maxStrfmtWidthPrec        = 1 << 20  // 1 MiB per specifier width/precision
	maxStrfmtArgDepth         = 64
	maxStrfmtArgNodes         = 65536
	maxJSONInputBytes         = 16 << 20 // 16 MiB
	maxJSONNestingDepth       = 256
	maxGJSONPathLen           = 4096
	maxGJSONPipeStages        = 4
	maxGJSONMultipathDepth    = 16
	maxKVSplitInputBytes      = 16 << 20 // 16 MiB
	maxKVSplitFields          = 100000
	maxURLInputBytes          = 16 << 20 // 16 MiB
	maxURLQueryParams         = 10000
	maxDecodeInputBytes       = 16 << 20 // 16 MiB
	maxGrokInputBytes         = grokpatterns.MaxGrokInputBytes
	maxSQLCoverInputBytes     = 4 << 20  // 4 MiB
	maxUserAgentInputBytes    = 64 << 10 // 64 KiB
	maxDateTimeFmtLen         = 4096
	maxDateTimeOutputBytes    = 64 << 10 // 64 KiB
	maxAppendListLen          = 1 << 20  // 1,048,576 elements
	maxWildcardPatternLen     = 4096
	maxWildcardPatternCount   = 256
	maxWildcardCacheSize      = 256
	maxXMLNestingDepth        = 256
	maxPtWindowSize           = 10000
	maxPtWindowTags           = 64
	maxSubPointsPerPoint      = 4096
	maxCacheStringBytes       = 4 << 20 // 4 MiB
	maxCacheCloneNodes        = 65536
	maxCacheExpirationSeconds = 365 * 24 * 3600
	maxReferTableQueryCols    = 256
	defaultMaxHTTPReqBodySize = 10 << 20 // 10 MiB
)

// jsonMaxDepth performs a single-pass iterative scan verifying that JSON
// container nesting ({ and [ outside string literals) never exceeds maxDepth,
// returning the observed maximum depth and whether the input is within bounds.
// This prevents fatal stack overflows in recursive validators/parsers (such as
// tidwall/gjson.Valid and encoding/json) on deeply nested inputs.
func jsonMaxDepth(s string, maxDepth int) (int, bool) {
	depth := 0
	maxSeen := 0
	n := len(s)
	for i := 0; i < n; i++ {
		switch s[i] {
		case '"':
			j := i + 1
			for {
				off := strings.IndexByte(s[j:], '"')
				if off < 0 {
					return maxSeen, true
				}
				q := j + off
				bs := 0
				for k := q - 1; k >= j && s[k] == '\\'; k-- {
					bs++
				}
				if bs&1 == 0 {
					i = q
					break
				}
				j = q + 1
			}
		case '{', '[':
			depth++
			if depth > maxDepth {
				return depth, false
			}
			if depth > maxSeen {
				maxSeen = depth
			}
		case '}', ']':
			if depth > 0 {
				depth--
			}
		}
	}
	return maxSeen, true
}

// checkJSONDepth reports whether JSON container nesting never exceeds maxDepth.
func checkJSONDepth(s string, maxDepth int) bool {
	if len(s) <= maxDepth {
		return true
	}
	_, ok := jsonMaxDepth(s, maxDepth)
	return ok
}

func safeMulCap(a, b, capVal int) int {
	if a <= 0 || b <= 0 {
		return 0
	}
	if a > capVal/b {
		return capVal + 1
	}
	return a * b
}

// estimateGJSONGroupBytes performs a zero-allocation iterative scan over JSON
// doc to bound the worst-case output size of GJSON's @group modifier
// (transposing object-of-arrays into array-of-objects, repeating each key
// across every element of its array value).
func estimateGJSONGroupBytes(s string, maxBytes int) (int, bool) {
	type groupFrame struct {
		isObj           bool
		inValue         bool
		curKeyLen       int
		elemCount       int
		transposedBytes int
	}

	var stack [maxJSONNestingDepth + 4]groupFrame
	top := 0
	totalTransposed := 0

	n := len(s)
	for i := 0; i < n; i++ {
		c := s[i]
		switch c {
		case ' ', '\t', '\n', '\r':
			continue
		case '"':
			// Scan JSON string literal.
			start := i
			i++
			for i < n {
				sc := s[i]
				if sc == '\\' {
					i += 2
					continue
				}
				if sc == '"' {
					break
				}
				i++
			}
			strLen := i - start + 1
			if top > 0 {
				f := &stack[top-1]
				if f.isObj && !f.inValue {
					f.curKeyLen = strLen
				} else if !f.isObj && f.elemCount == 0 {
					f.elemCount = 1
				}
			}
		case '{':
			if top > 0 && !stack[top-1].isObj && stack[top-1].elemCount == 0 {
				stack[top-1].elemCount = 1
			}
			if top >= len(stack) {
				return maxBytes + 1, false
			}
			stack[top] = groupFrame{isObj: true}
			top++
		case '[':
			if top > 0 && !stack[top-1].isObj && stack[top-1].elemCount == 0 {
				stack[top-1].elemCount = 1
			}
			if top >= len(stack) {
				return maxBytes + 1, false
			}
			stack[top] = groupFrame{isObj: false}
			top++
		case ':':
			if top > 0 && stack[top-1].isObj {
				stack[top-1].inValue = true
			}
		case ',':
			if top > 0 {
				f := &stack[top-1]
				if f.isObj {
					f.inValue = false
					f.curKeyLen = 0
				} else {
					if f.elemCount == 0 {
						f.elemCount = 1
					}
					f.elemCount++
				}
			}
		case ']':
			if top > 0 && !stack[top-1].isObj {
				arrElems := stack[top-1].elemCount
				top--
				if top > 0 && stack[top-1].isObj && stack[top-1].inValue && arrElems > 0 {
					parent := &stack[top-1]
					add := safeMulCap(parent.curKeyLen+4, arrElems, maxBytes)
					if add > maxBytes-parent.transposedBytes {
						return maxBytes + 1, false
					}
					parent.transposedBytes += add
				}
			}
		case '}':
			if top > 0 && stack[top-1].isObj {
				objBytes := stack[top-1].transposedBytes
				top--
				if objBytes > maxBytes-totalTransposed {
					return maxBytes + 1, false
				}
				totalTransposed += objBytes
			}
		default:
			if top > 0 && !stack[top-1].isObj && stack[top-1].elemCount == 0 {
				stack[top-1].elemCount = 1
			}
		}
	}
	if totalTransposed > maxBytes {
		return maxBytes + 1, false
	}
	if len(s) > totalTransposed {
		return len(s), true
	}
	return totalTransposed, true
}

// validateGJSONPath bounds GJSON path amplification (multipath fan-out, chained
// pipes, @pretty indentation expansion, @group key transposition, and @tostr
// escaping) BEFORE gjson.Get allocates memory.
func validateGJSONPath(cont string, jsonDepth int, jpath string) bool {
	if len(jpath) > maxGJSONPathLen {
		return false
	}
	if jpath == "" {
		return true
	}

	estBytes := len(cont)
	if estBytes < 16 {
		estBytes = 16
	}
	if estBytes > maxJSONInputBytes {
		return false
	}

	pipes := 0
	tostrCount := 0
	stageMult := 1
	var mpStack [maxGJSONMultipathDepth]int // item counts for active multipath '[' or '{'
	mpTop := 0
	parenDepth := 0
	inQuote := byte(0)

	finishStage := func() bool {
		// Unclosed multipaths still contribute their accumulated branches.
		for mpTop > 0 {
			mpTop--
			stageMult = safeMulCap(stageMult, mpStack[mpTop], maxJSONInputBytes)
		}
		estBytes = safeMulCap(estBytes, stageMult, maxJSONInputBytes)
		stageMult = 1
		return estBytes <= maxJSONInputBytes
	}

	n := len(jpath)
	prevWasUnescapedHash := false
	for i := 0; i < n; i++ {
		c := jpath[i]
		if c == '\\' {
			prevWasUnescapedHash = false
			i++
			continue
		}
		if inQuote != 0 {
			if c == inQuote {
				inQuote = 0
			}
			prevWasUnescapedHash = false
			continue
		}

		// Track query predicates #( ... ) only when preceded by an unescaped '#'
		// (a bare '(' is a literal JSON key name and must NOT suppress validation).
		// Even inside #(...), pipes/multipaths/@modifiers are still validated so
		// nested queries like items.#(@pretty==1) cannot bypass amplification caps.
		if parenDepth > 0 {
			if c == '"' {
				inQuote = c
				prevWasUnescapedHash = false
				continue
			}
			if c == '(' {
				parenDepth++
				prevWasUnescapedHash = false
				continue
			}
			if c == ')' {
				parenDepth--
				prevWasUnescapedHash = false
				continue
			}
		} else if c == '(' && prevWasUnescapedHash {
			parenDepth = 1
			prevWasUnescapedHash = false
			continue
		}

		prevWasUnescapedHash = (c == '#')

		switch c {
		case '|':
			if !finishStage() {
				return false
			}
			pipes++
			if pipes > maxGJSONPipeStages {
				return false
			}
		case '[', '{':
			if mpTop >= maxGJSONMultipathDepth {
				return false
			}
			mpStack[mpTop] = 1
			mpTop++
		case ',':
			if mpTop > 0 {
				mpStack[mpTop-1]++
				if mpStack[mpTop-1] > maxJSONInputBytes {
					return false
				}
			}
		case ']', '}':
			if mpTop > 0 {
				mpTop--
				stageMult = safeMulCap(stageMult, mpStack[mpTop], maxJSONInputBytes)
				if safeMulCap(estBytes, stageMult, maxJSONInputBytes) > maxJSONInputBytes {
					return false
				}
			}
		case '@':
			// Parse modifier name up to '.', '|', ':', ',', ']', '}', ')', or end.
			j := i + 1
			for j < n && jpath[j] != '.' && jpath[j] != '|' && jpath[j] != ':' &&
				jpath[j] != ',' && jpath[j] != ']' && jpath[j] != '}' && jpath[j] != ')' &&
				jpath[j] != '=' && jpath[j] != '!' && jpath[j] != '<' && jpath[j] != '>' {
				j++
			}
			mod := jpath[i+1 : j]
			modFactor := 2
			switch mod {
			case "this":
				modFactor = 1
			case "group":
				groupEst, ok := estimateGJSONGroupBytes(cont, maxJSONInputBytes)
				if !ok {
					return false
				}
				if groupEst > estBytes {
					estBytes = groupEst
				}
				modFactor = 2
			case "tostr":
				tostrCount++
				if tostrCount > 2 {
					return false
				}
				modFactor = 6
			case "pretty":
				indentWidth := 2
				if j < n && jpath[j] == ':' {
					// Scan @pretty:{...} JSON options strictly: reject unclosed braces
					// or oversized options (>64 bytes) so options can never swallow paths
					// or inject huge indent strings.
					optStart := j + 1
					optEnd := optStart
					braceDepth := 0
					optInStr := false
					for optEnd < n {
						oc := jpath[optEnd]
						if optInStr {
							if oc == '\\' {
								optEnd += 2
								continue
							}
							if oc == '"' {
								optInStr = false
							}
						} else {
							switch oc {
							case '"':
								optInStr = true
							case '{':
								braceDepth++
							case '}':
								if braceDepth > 0 {
									braceDepth--
								}
								if braceDepth == 0 {
									optEnd++
									goto donePrettyOpt
								}
							case '|':
								if braceDepth == 0 {
									goto donePrettyOpt
								}
							}
						}
						optEnd++
					}
				donePrettyOpt:
					if optInStr || braceDepth != 0 {
						return false
					}
					optLen := optEnd - optStart
					if optLen > 64 {
						return false
					}
					if optLen > indentWidth {
						indentWidth = optLen
					}
					j = optEnd
				}
				d := jsonDepth
				if d < 1 {
					d = 1
				}
				modFactor = safeMulCap(d+1, indentWidth, maxJSONInputBytes) + 8
				if modFactor < 8 {
					modFactor = 8
				}
			}
			stageMult = safeMulCap(stageMult, modFactor, maxJSONInputBytes)
			if safeMulCap(estBytes, stageMult, maxJSONInputBytes) > maxJSONInputBytes {
				return false
			}
			i = j - 1
		}
	}
	if parenDepth != 0 || inQuote != 0 {
		return false
	}
	return finishStage()
}

// safeJSONValid checks input size and nesting depth before invoking gjson.Valid
// so deeply nested inputs cannot trigger an unrecoverable stack overflow.
func safeJSONValid(s string) bool {
	if len(s) > maxJSONInputBytes || !checkJSONDepth(s, maxJSONNestingDepth) {
		return false
	}
	return gjson.Valid(s)
}

// safeJSONValidPV behaves identically to safeJSONValid while sharing the
// per-point memoized jsonMaxDepth result on pv across valid_json/json/gjson.
func safeJSONValidPV(pv *ptinput.PointView, s string) bool {
	if len(s) > maxJSONInputBytes {
		return false
	}
	if pv != nil {
		_, depthOK, hit := pv.CachedJSONDepth(s)
		if !hit {
			depth, ok := jsonMaxDepth(s, maxJSONNestingDepth)
			pv.CacheJSONDepth(s, depth, ok)
			depthOK = ok
		}
		if !depthOK {
			return false
		}
	} else if !checkJSONDepth(s, maxJSONNestingDepth) {
		return false
	}
	return gjson.Valid(s)
}

// checkXMLDepth performs a lightweight iterative scan verifying that XML element
// nesting does not exceed maxDepth before xmlquery parses or walks the DOM.
func checkXMLDepth(s string, maxDepth int) bool {
	if len(s) < maxDepth*3 {
		return true
	}
	depth := 0
	n := len(s)
	for i := 0; i < n; i++ {
		if s[i] != '<' {
			continue
		}
		if i+1 >= n {
			break
		}
		next := s[i+1]
		switch {
		case next == '!':
			// Comment <!-- ... -->, CDATA <![CDATA[ ... ]]>, or DOCTYPE <! ... >
			if strings.HasPrefix(s[i:], "<!--") {
				if end := strings.Index(s[i+4:], "-->"); end >= 0 {
					i = i + 4 + end + 2
				} else {
					return true
				}
			} else if strings.HasPrefix(s[i:], "<![CDATA[") {
				if end := strings.Index(s[i+9:], "]]>"); end >= 0 {
					i = i + 9 + end + 2
				} else {
					return true
				}
			} else {
				if end := strings.IndexByte(s[i+2:], '>'); end >= 0 {
					i = i + 2 + end
				} else {
					return true
				}
			}
		case next == '?':
			if end := strings.Index(s[i+2:], "?>"); end >= 0 {
				i = i + 2 + end + 1
			} else {
				return true
			}
		case next == '/':
			if depth > 0 {
				depth--
			}
			if end := strings.IndexByte(s[i+2:], '>'); end >= 0 {
				i = i + 2 + end
			} else {
				return true
			}
		default:
			// Opening or self-closing tag: scan to closing '>' skipping quoted attrs.
			j := i + 1
			var quote byte
			for j < n {
				c := s[j]
				if quote != 0 {
					if c == quote {
						quote = 0
					}
				} else if c == '"' || c == '\'' {
					quote = c
				} else if c == '>' {
					break
				}
				j++
			}
			if j >= n {
				return true
			}
			selfClosing := j > i+1 && s[j-1] == '/'
			if !selfClosing {
				depth++
				if depth > maxDepth {
					return false
				}
			}
			i = j
		}
	}
	return true
}

// safeSprintf formats fmts with args while enforcing maxStrfmtOutputBytes BEFORE
// fmt.Sprintf allocates memory, guarding against:
//   - giant literal widths/precisions (%999999999s, %0999999999d, %.999999999f),
//   - giant dynamic * widths/precisions (%*s, %[1]*s, %.*f, negative widths),
//   - cumulative output exceeding 16 MiB across multiple directives or repeated %[1]s,
//   - extra unused arguments (%!(EXTRA ...)),
//   - cyclic or excessively deep/large composite arguments (map/list).
func safeSprintf(fmts string, args []any) (string, error) {
	if err := validateFormatBudget(fmts, args, maxStrfmtOutputBytes); err != nil {
		return "", err
	}
	out := fmt.Sprintf(fmts, args...)
	if len(out) > maxStrfmtOutputBytes {
		return "", fmt.Errorf("strfmt output exceeds max size %d bytes", maxStrfmtOutputBytes)
	}
	return out, nil
}

func validateFormatBudget(fmts string, args []any, maxBytes int) error {
	if len(fmts) > maxBytes {
		return fmt.Errorf("strfmt format exceeds max size %d bytes", maxBytes)
	}

	var usedStack [16]bool
	var used []bool
	if len(args) <= len(usedStack) {
		used = usedStack[:len(args)]
	} else {
		used = make([]bool, len(args))
	}

	budget := 0
	argNum := 0
	n := len(fmts)

	widthLimit := maxStrfmtWidthPrec
	if maxBytes < widthLimit {
		widthLimit = maxBytes
	}

	addBudget := func(delta int) error {
		if delta < 0 || delta > maxBytes-budget {
			return fmt.Errorf("strfmt output exceeds max size %d bytes", maxBytes)
		}
		budget += delta
		return nil
	}

	for i := 0; i < n; {
		pct := strings.IndexByte(fmts[i:], '%')
		if pct < 0 {
			if err := addBudget(n - i); err != nil {
				return err
			}
			break
		}
		if err := addBudget(pct); err != nil {
			return err
		}
		i += pct + 1
		if i >= n {
			// Trailing '%' renders "%!(NOVERB)"
			if err := addBudget(10); err != nil {
				return err
			}
			break
		}

		// Flags: +, -, #, ' ', 0
		hasSpaceFlag := false
		hasHashFlag := false
		for i < n {
			switch fmts[i] {
			case '+', '-', '0':
				i++
				continue
			case '#':
				hasHashFlag = true
				i++
				continue
			case ' ':
				hasSpaceFlag = true
				i++
				continue
			}
			break
		}

		// Optional explicit arg index [n] before width.
		if idx, wid, ok := parseFmtArgIndex(fmts, i); ok {
			argNum = idx - 1
			i += wid
		}

		// Optional width: '*' or digits.
		width := 0
		if i < n && fmts[i] == '*' {
			i++
			if argNum >= 0 && argNum < len(args) {
				used[argNum] = true
				w, ok := fmtArgToAbsInt(args[argNum], widthLimit)
				if !ok {
					return fmt.Errorf("strfmt width exceeds max size %d bytes", widthLimit)
				}
				width = w
			}
			argNum++
		} else if i < n && fmts[i] >= '0' && fmts[i] <= '9' {
			w, nextI, ok := parseFmtNumber(fmts, i, widthLimit)
			if !ok {
				return fmt.Errorf("strfmt width exceeds max size %d bytes", widthLimit)
			}
			width = w
			i = nextI
		}

		// Optional precision: '.' followed by optional [n] and '*' or digits.
		prec := 0
		precSet := false
		if i < n && fmts[i] == '.' {
			precSet = true
			i++
			if idx, wid, ok := parseFmtArgIndex(fmts, i); ok {
				argNum = idx - 1
				i += wid
			}
			if i < n && fmts[i] == '*' {
				i++
				if argNum >= 0 && argNum < len(args) {
					used[argNum] = true
					p, ok := fmtArgToPrecInt(args[argNum], widthLimit)
					if !ok {
						return fmt.Errorf("strfmt precision exceeds max size %d bytes", widthLimit)
					}
					prec = p
				}
				argNum++
			} else if i < n && fmts[i] >= '0' && fmts[i] <= '9' {
				p, nextI, ok := parseFmtNumber(fmts, i, widthLimit)
				if !ok {
					return fmt.Errorf("strfmt precision exceeds max size %d bytes", widthLimit)
				}
				prec = p
				i = nextI
			}
		}

		// Optional explicit arg index [n] before verb.
		if idx, wid, ok := parseFmtArgIndex(fmts, i); ok {
			argNum = idx - 1
			i += wid
		}

		if i >= n {
			if err := addBudget(10); err != nil {
				return err
			}
			break
		}

		verb, runeSize := utf8.DecodeRuneInString(fmts[i:])
		i += runeSize

		if verb == '%' {
			est := 1
			if width > est {
				est = width
			}
			if err := addBudget(est); err != nil {
				return err
			}
			continue
		}

		if width > maxBytes || prec > maxBytes {
			return fmt.Errorf("strfmt width/precision exceeds max size %d bytes", maxBytes)
		}

		verbEst := 0
		if argNum >= 0 && argNum < len(args) {
			used[argNum] = true
			est, err := estimateFmtArgBytes(args[argNum], verb, hasSpaceFlag, hasHashFlag, width, prec, precSet, maxBytes-budget)
			if err != nil {
				return err
			}
			verbEst = est
		} else {
			// %!(MISSING) or %!(BADINDEX)
			verbEst = 16
			if width > verbEst {
				verbEst = width
			}
		}
		argNum++
		if err := addBudget(verbEst); err != nil {
			return err
		}
	}

	// Account for unused extra arguments rendered as %!(EXTRA type=value).
	for idx, u := range used {
		if u {
			continue
		}
		est, err := estimateFmtArgBytes(args[idx], 'v', false, false, 0, 0, false, maxBytes-budget)
		if err != nil {
			return err
		}
		if err := addBudget(est + 16); err != nil {
			return err
		}
	}

	return nil
}

// parseFmtArgIndex parses an explicit Go fmt argument index "[N]" at s[i:].
func parseFmtArgIndex(s string, i int) (index int, wid int, ok bool) {
	if i >= len(s) || s[i] != '[' {
		return 0, 0, false
	}
	j := i + 1
	if j >= len(s) || s[j] < '0' || s[j] > '9' {
		return 0, 0, false
	}
	val := 0
	for j < len(s) && s[j] >= '0' && s[j] <= '9' {
		if val > 1_000_000 {
			val = 1_000_001
		} else {
			val = val*10 + int(s[j]-'0')
		}
		j++
	}
	if j >= len(s) || s[j] != ']' {
		return 0, 0, false
	}
	return val, j - i + 1, true
}

func parseFmtNumber(s string, i, limit int) (num int, nextI int, ok bool) {
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		d := int(s[i] - '0')
		if num > (limit-d)/10 {
			return 0, i, false
		}
		num = num*10 + d
		i++
	}
	return num, i, true
}

func fmtArgToInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case int32:
		return int64(x), true
	case int16:
		return int64(x), true
	case int8:
		return int64(x), true
	case uint:
		if uint64(x) > math.MaxInt64 {
			return math.MaxInt64, true
		}
		return int64(x), true
	case uint64:
		if x > math.MaxInt64 {
			return math.MaxInt64, true
		}
		return int64(x), true
	case uint32:
		return int64(x), true
	case uint16:
		return int64(x), true
	case uint8:
		return int64(x), true
	default:
		return 0, false
	}
}

func fmtArgToAbsInt(v any, limit int) (int, bool) {
	n, ok := fmtArgToInt64(v)
	if !ok {
		return 0, true // non-int renders %!(BADWIDTH)
	}
	if n == math.MinInt64 {
		return 0, false
	}
	if n < 0 {
		n = -n
	}
	if n > int64(limit) {
		return 0, false
	}
	return int(n), true
}

func fmtArgToPrecInt(v any, limit int) (int, bool) {
	n, ok := fmtArgToInt64(v)
	if !ok {
		return 0, true // non-int renders %!(BADPREC)
	}
	if n < 0 {
		return 0, true // negative * precision is ignored by Go fmt
	}
	if n > int64(limit) {
		return 0, false
	}
	return int(n), true
}

func applyScalarWidthPrec(baseEst int, verb rune, width, prec int, precSet, isInt, isFloat bool, remaining int) (int, error) {
	est := baseEst
	if precSet && prec > 0 {
		if isFloat {
			switch verb {
			case 'f', 'F', 'e', 'E', 'g', 'G', 'v', 'x', 'X':
				// Float verbs can output up to ~316 integer digits (1e308) plus prec digits.
				fEst := prec + 320
				if fEst > est {
					est = fEst
				}
			}
		} else if isInt {
			switch verb {
			case 'd', 'b', 'o', 'O', 'x', 'X', 'U', 'p', 'v':
				if prec > est {
					est = prec
				}
			}
		} else if verb == 'x' || verb == 'X' {
			if prec > est {
				est = prec
			}
		}
	}
	if width > est {
		est = width
	}
	if est > remaining {
		return 0, fmt.Errorf("strfmt output exceeds max size %d bytes", maxStrfmtOutputBytes)
	}
	return est, nil
}

func estimateFmtArgBytes(arg any, verb rune, spaceFlag, hashFlag bool, width, prec int, precSet bool, remaining int) (int, error) {
	if remaining < 0 {
		return 0, fmt.Errorf("strfmt output exceeds max size %d bytes", maxStrfmtOutputBytes)
	}
	if verb == 'T' {
		// Still inspect container args for cycles, though %T itself prints only the type name.
		switch arg.(type) {
		case []any, map[string]any:
			nodes := 0
			if _, err := estimateCompositeBytesRec(arg, 0, 'v', false, false, 0, 0, false, maxStrfmtOutputBytes, &nodes, nil); err != nil {
				return 0, err
			}
		}
		return applyScalarWidthPrec(32, verb, width, prec, precSet, false, false, remaining)
	}
	switch v := arg.(type) {
	case nil:
		return applyScalarWidthPrec(5, verb, width, prec, precSet, false, false, remaining)
	case bool:
		return applyScalarWidthPrec(5, verb, width, prec, precSet, false, false, remaining)
	case int, int64, int32, int16, int8, uint, uint64, uint32, uint16, uint8:
		base := 24
		if verb == 'b' {
			base = 68
		}
		return applyScalarWidthPrec(base, verb, width, prec, precSet, true, false, remaining)
	case float64:
		base := 32
		if (verb == 'f' || verb == 'F') && !math.IsNaN(v) && !math.IsInf(v, 0) {
			if av := math.Abs(v); av >= 1e15 {
				base = int(math.Log10(av)) + 16
			}
		}
		return applyScalarWidthPrec(base, verb, width, prec, precSet, false, true, remaining)
	case float32:
		base := 32
		if (verb == 'f' || verb == 'F') && !math.IsNaN(float64(v)) && !math.IsInf(float64(v), 0) {
			if av := math.Abs(float64(v)); av >= 1e15 {
				base = int(math.Log10(av)) + 16
			}
		}
		return applyScalarWidthPrec(base, verb, width, prec, precSet, false, true, remaining)
	case string:
		base, err := estimateFmtStringBytes(v, verb, spaceFlag, hashFlag, remaining)
		if err != nil {
			return 0, err
		}
		return applyScalarWidthPrec(base, verb, width, prec, precSet, false, false, remaining)
	case []byte:
		switch verb {
		case 'v':
			// Go fmt formats []byte under %v as "[b0 b1 ...]" applying width and
			// precision to EVERY uint8 element!
			perElem := 4
			if hashFlag {
				perElem = 6
			}
			if width > perElem {
				perElem = width
			}
			if precSet && prec > perElem {
				perElem = prec
			}
			if len(v) > remaining/perElem {
				return 0, fmt.Errorf("strfmt output exceeds max size %d bytes", maxStrfmtOutputBytes)
			}
			total := len(v)*perElem + 16
			if width > total {
				total = width
			}
			if total > remaining {
				return 0, fmt.Errorf("strfmt output exceeds max size %d bytes", maxStrfmtOutputBytes)
			}
			return total, nil
		default:
			var sv string
			if len(v) > 0 {
				sv = unsafe.String(unsafe.SliceData(v), len(v))
			}
			base, err := estimateFmtStringBytes(sv, verb, spaceFlag, hashFlag, remaining)
			if err != nil {
				return 0, err
			}
			return applyScalarWidthPrec(base, verb, width, prec, precSet, false, false, remaining)
		}
	case []any, map[string]any:
		nodes := 0
		est, err := estimateCompositeBytesRec(v, 0, verb, spaceFlag, hashFlag, width, prec, precSet, remaining, &nodes, nil)
		if err != nil {
			return 0, err
		}
		if width > est {
			est = width
		}
		if est > remaining {
			return 0, fmt.Errorf("strfmt output exceeds max size %d bytes", maxStrfmtOutputBytes)
		}
		return est, nil
	default:
		return applyScalarWidthPrec(32, verb, width, prec, precSet, false, false, remaining)
	}
}

func estimateFmtStringBytes(s string, verb rune, spaceFlag, hashFlag bool, remaining int) (int, error) {
	if hashFlag && verb == 'v' {
		verb = 'q'
	}
	switch verb {
	case 'x', 'X':
		mult := 2
		extra := 0
		if hashFlag && spaceFlag {
			mult = 5 // "0xXX " per byte
		} else if spaceFlag {
			mult = 3 // "XX " per byte
		} else if hashFlag {
			extra = 2 // "0x..."
		}
		if len(s) > (remaining-extra)/mult {
			return 0, fmt.Errorf("strfmt output exceeds max size %d bytes", maxStrfmtOutputBytes)
		}
		return len(s)*mult + extra, nil
	case 'q':
		if len(s) > remaining {
			return 0, fmt.Errorf("strfmt output exceeds max size %d bytes", maxStrfmtOutputBytes)
		}
		if len(s) <= 64 {
			est := len(s)*4 + 2
			if est > remaining {
				return 0, fmt.Errorf("strfmt output exceeds max size %d bytes", maxStrfmtOutputBytes)
			}
			return est, nil
		}
		est := 2
		for i := 0; i < len(s); i++ {
			b := s[i]
			if b >= 0x20 && b < 0x7f && b != '"' && b != '\\' {
				est++
			} else if b == '"' || b == '\\' {
				est += 2
			} else {
				est += 4
			}
			if est > remaining {
				return 0, fmt.Errorf("strfmt output exceeds max size %d bytes", maxStrfmtOutputBytes)
			}
		}
		return est, nil
	default:
		if len(s) > remaining {
			return 0, fmt.Errorf("strfmt output exceeds max size %d bytes", maxStrfmtOutputBytes)
		}
		return len(s), nil
	}
}

type compositeVisitKey struct {
	ptr    uintptr
	length int
	isMap  bool
}

func estimateCompositeBytesRec(v any, depth int, verb rune, spaceFlag, hashFlag bool, width, prec int, precSet bool, remaining int, nodes *int, active map[compositeVisitKey]struct{}) (int, error) {
	if remaining < 0 {
		return 0, fmt.Errorf("strfmt output exceeds max size %d bytes", maxStrfmtOutputBytes)
	}
	switch c := v.(type) {
	case nil:
		return applyScalarWidthPrec(5, verb, width, prec, precSet, false, false, remaining)
	case bool:
		return applyScalarWidthPrec(5, verb, width, prec, precSet, false, false, remaining)
	case int, int64, int32, int16, int8, uint, uint64, uint32, uint16, uint8:
		base := 24
		if verb == 'b' {
			base = 68
		}
		return applyScalarWidthPrec(base, verb, width, prec, precSet, true, false, remaining)
	case float64:
		base := 24
		if (verb == 'f' || verb == 'F') && !math.IsNaN(c) && !math.IsInf(c, 0) {
			if av := math.Abs(c); av >= 1e15 {
				base = int(math.Log10(av)) + 16
			}
		}
		return applyScalarWidthPrec(base, verb, width, prec, precSet, false, true, remaining)
	case float32:
		base := 24
		if (verb == 'f' || verb == 'F') && !math.IsNaN(float64(c)) && !math.IsInf(float64(c), 0) {
			if av := math.Abs(float64(c)); av >= 1e15 {
				base = int(math.Log10(av)) + 16
			}
		}
		return applyScalarWidthPrec(base, verb, width, prec, precSet, false, true, remaining)
	case string:
		base, err := estimateFmtStringBytes(c, verb, spaceFlag, hashFlag, remaining)
		if err != nil {
			return 0, err
		}
		return applyScalarWidthPrec(base, verb, width, prec, precSet, false, false, remaining)
	case []byte:
		switch verb {
		case 'x', 'X', 'q', 's':
			var sv string
			if len(c) > 0 {
				sv = unsafe.String(unsafe.SliceData(c), len(c))
			}
			base, err := estimateFmtStringBytes(sv, verb, spaceFlag, hashFlag, remaining)
			if err != nil {
				return 0, err
			}
			return applyScalarWidthPrec(base, verb, width, prec, precSet, false, false, remaining)
		default:
			perElem := 4
			if hashFlag {
				perElem = 6
			}
			if width > perElem {
				perElem = width
			}
			if precSet && prec > perElem {
				perElem = prec
			}
			if len(c) > remaining/perElem {
				return 0, fmt.Errorf("strfmt output exceeds max size %d bytes", maxStrfmtOutputBytes)
			}
			total := len(c)*perElem + 16
			if width > total {
				total = width
			}
			if total > remaining {
				return 0, fmt.Errorf("strfmt output exceeds max size %d bytes", maxStrfmtOutputBytes)
			}
			return total, nil
		}
	case []any:
		if depth >= maxStrfmtArgDepth {
			return 0, fmt.Errorf("strfmt argument exceeds max nesting depth %d", maxStrfmtArgDepth)
		}
		*nodes++
		if *nodes > maxStrfmtArgNodes {
			return 0, fmt.Errorf("strfmt argument exceeds max element count %d", maxStrfmtArgNodes)
		}
		var key compositeVisitKey
		if len(c) > 0 {
			if ptr := reflect.ValueOf(c).Pointer(); ptr != 0 {
				key = compositeVisitKey{ptr: ptr, length: len(c)}
				if active != nil {
					if _, cyc := active[key]; cyc {
						return 0, fmt.Errorf("strfmt argument contains cyclic reference")
					}
				} else {
					active = make(map[compositeVisitKey]struct{}, 4)
				}
				active[key] = struct{}{}
				defer delete(active, key)
			}
		}
		total := 2
		if hashFlag {
			total = 16 // "[]interface {}{}"
		}
		for _, elem := range c {
			if total > remaining {
				return 0, fmt.Errorf("strfmt output exceeds max size %d bytes", maxStrfmtOutputBytes)
			}
			est, err := estimateCompositeBytesRec(elem, depth+1, verb, spaceFlag, hashFlag, width, prec, precSet, remaining-total, nodes, active)
			if err != nil {
				return 0, err
			}
			total += est + 2
		}
		if total > remaining {
			return 0, fmt.Errorf("strfmt output exceeds max size %d bytes", maxStrfmtOutputBytes)
		}
		return total, nil
	case map[string]any:
		if depth >= maxStrfmtArgDepth {
			return 0, fmt.Errorf("strfmt argument exceeds max nesting depth %d", maxStrfmtArgDepth)
		}
		*nodes++
		if *nodes > maxStrfmtArgNodes {
			return 0, fmt.Errorf("strfmt argument exceeds max element count %d", maxStrfmtArgNodes)
		}
		var key compositeVisitKey
		if ptr := reflect.ValueOf(c).Pointer(); ptr != 0 {
			key = compositeVisitKey{ptr: ptr, isMap: true}
			if active != nil {
				if _, cyc := active[key]; cyc {
					return 0, fmt.Errorf("strfmt argument contains cyclic reference")
				}
			} else {
				active = make(map[compositeVisitKey]struct{}, 4)
			}
			active[key] = struct{}{}
			defer delete(active, key)
		}
		total := 5 // "map[]"
		if hashFlag {
			total = 24 // "map[string]interface {}{}"
		}
		for k, elem := range c {
			kBase, err := estimateFmtStringBytes(k, verb, spaceFlag, hashFlag, remaining-total)
			if err != nil {
				return 0, err
			}
			kEst, err := applyScalarWidthPrec(kBase, verb, width, prec, precSet, false, false, remaining-total)
			if err != nil {
				return 0, err
			}
			kEst += 2
			if kEst > remaining-total {
				return 0, fmt.Errorf("strfmt output exceeds max size %d bytes", maxStrfmtOutputBytes)
			}
			total += kEst
			est, err := estimateCompositeBytesRec(elem, depth+1, verb, spaceFlag, hashFlag, width, prec, precSet, remaining-total, nodes, active)
			if err != nil {
				return 0, err
			}
			total += est
		}
		if total > remaining {
			return 0, fmt.Errorf("strfmt output exceeds max size %d bytes", maxStrfmtOutputBytes)
		}
		return total, nil
	default:
		return applyScalarWidthPrec(32, verb, width, prec, precSet, false, false, remaining)
	}
}

// parseUserAgentBounded limits User-Agent input length before invoking
// mssola/user_agent to prevent CPU/memory amplification on huge payloads.
func parseUserAgentBounded(s string) *user_agent.UserAgent {
	if len(s) > maxUserAgentInputBytes {
		cut := maxUserAgentInputBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut]
	}
	return user_agent.New(s)
}

// sliceStringRunes returns s[start:end] in rune indices with exact Go []rune
// semantics and zero allocations on valid UTF-8 strings.
func sliceStringRunes(s string, start, end int64) string {
	if start < 0 || start >= end {
		return ""
	}
	// Fast byte/UTF-8 walk without allocating []rune.
	var (
		runeIdx   int64
		startByte = -1
		endByte   = len(s)
		invalid   = false
	)
	for bytePos := 0; bytePos < len(s); {
		if runeIdx == start {
			startByte = bytePos
		}
		if runeIdx == end {
			endByte = bytePos
			break
		}
		if s[bytePos] < utf8.RuneSelf {
			bytePos++
		} else {
			r, size := utf8.DecodeRuneInString(s[bytePos:])
			if r == utf8.RuneError && size == 1 {
				invalid = true
				break
			}
			bytePos += size
		}
		runeIdx++
	}
	if invalid {
		// Preserve exact []rune replacement-char semantics on invalid UTF-8.
		runes := []rune(s)
		lenRunes := int64(len(runes))
		if end > lenRunes {
			end = lenRunes
		}
		if start < 0 || end > lenRunes || start > end {
			return ""
		}
		return string(runes[start:end])
	}
	if startByte < 0 {
		return ""
	}
	return s[startByte:endByte]
}

// regexpHasStartAnchor reports whether re contains start-of-text/line or word
// boundary assertions that depend on the byte preceding the search slice.
func regexpHasStartAnchor(re *regexp.Regexp) bool {
	if re == nil {
		return false
	}
	parsed, err := syntax.Parse(re.String(), syntax.Perl)
	if err != nil {
		return true
	}
	return syntaxHasStartAnchorNode(parsed)
}

func syntaxHasStartAnchorNode(re *syntax.Regexp) bool {
	if re == nil {
		return false
	}
	switch re.Op {
	case syntax.OpBeginLine, syntax.OpBeginText, syntax.OpWordBoundary, syntax.OpNoWordBoundary:
		return true
	}
	for _, sub := range re.Sub {
		if syntaxHasStartAnchorNode(sub) {
			return true
		}
	}
	return false
}

// Shared bounded wildcard regexp cache used by json_all and pt_kvs_set_map.
var (
	wildcardPatternCacheMu sync.RWMutex
	wildcardPatternCache   = make(map[string]*regexp.Regexp, 32)
)

func compileWildcardPatternCached(pattern string) (*regexp.Regexp, error) {
	if len(pattern) > maxWildcardPatternLen {
		return nil, fmt.Errorf("wildcard pattern length %d exceeds max %d", len(pattern), maxWildcardPatternLen)
	}

	wildcardPatternCacheMu.RLock()
	re, ok := wildcardPatternCache[pattern]
	wildcardPatternCacheMu.RUnlock()
	if ok {
		return re, nil
	}

	compiled, err := regexp.Compile("^" + ptKvsWildcardToRegexp(pattern) + "$")
	if err != nil {
		return nil, err
	}

	wildcardPatternCacheMu.Lock()
	if len(wildcardPatternCache) >= maxWildcardCacheSize {
		wildcardPatternCache = make(map[string]*regexp.Regexp, 32)
	}
	wildcardPatternCache[pattern] = compiled
	wildcardPatternCacheMu.Unlock()
	return compiled, nil
}

// estimateJSONEscapedStringBytes estimates the JSON-encoded byte length of s,
// aborting as soon as it exceeds remaining (accounting for \u00XX escapes).
func estimateJSONEscapedStringBytes(s string, remaining int) (int, bool) {
	if len(s)+2 > remaining {
		return 0, false
	}
	est := 2
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b < 0x20 || b == '<' || b == '>' || b == '&' {
			est += 6
		} else if b == '"' || b == '\\' {
			est += 2
		} else {
			est++
		}
		if est > remaining {
			return 0, false
		}
	}
	return est, true
}

// checkCompositeBounds verifies that a composite value (map/list/string) has no
// reference cycles and fits within depth, node-count, and cumulative byte budgets
// (blocking exponential DAG memory amplification before cloning or JSON marshaling).
func checkCompositeBounds(v any, maxDepth, maxNodes, maxTotalBytes int) error {
	nodes := 0
	totalBytes := 0
	return checkCompositeBoundsRec(v, 0, maxDepth, maxNodes, maxTotalBytes, &nodes, &totalBytes, nil)
}

func checkCompositeBoundsRec(v any, depth, maxDepth, maxNodes, maxTotalBytes int, nodes, totalBytes *int, active map[compositeVisitKey]struct{}) error {
	addBytes := func(n int) error {
		if maxTotalBytes > 0 {
			if n < 0 || n > maxTotalBytes-*totalBytes {
				return fmt.Errorf("value exceeds max total size %d bytes", maxTotalBytes)
			}
			*totalBytes += n
		}
		return nil
	}

	*nodes++
	if *nodes > maxNodes {
		return fmt.Errorf("value exceeds max element count %d", maxNodes)
	}

	switch c := v.(type) {
	case string:
		if maxTotalBytes > 0 {
			est, ok := estimateJSONEscapedStringBytes(c, maxTotalBytes-*totalBytes)
			if !ok {
				return fmt.Errorf("value exceeds max total size %d bytes", maxTotalBytes)
			}
			*totalBytes += est
		}
		return nil
	case []byte:
		// Base64 JSON encoding expands []byte by 4/3 + 2 quotes.
		return addBytes((len(c)+2)/3*4 + 2)
	case nil, bool:
		return addBytes(6)
	case int, int64, int32, int16, int8, uint, uint64, uint32, uint16, uint8, float64, float32:
		return addBytes(24)
	case []any:
		if depth >= maxDepth {
			return fmt.Errorf("value exceeds max nesting depth %d", maxDepth)
		}
		if err := addBytes(2); err != nil {
			return err
		}
		if len(c) > 0 {
			if ptr := reflect.ValueOf(c).Pointer(); ptr != 0 {
				key := compositeVisitKey{ptr: ptr, length: len(c)}
				if active != nil {
					if _, cyc := active[key]; cyc {
						return fmt.Errorf("value contains cyclic reference")
					}
				} else {
					active = make(map[compositeVisitKey]struct{}, 4)
				}
				active[key] = struct{}{}
				defer delete(active, key)
			}
		}
		for _, elem := range c {
			if err := checkCompositeBoundsRec(elem, depth+1, maxDepth, maxNodes, maxTotalBytes, nodes, totalBytes, active); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		if depth >= maxDepth {
			return fmt.Errorf("value exceeds max nesting depth %d", maxDepth)
		}
		if err := addBytes(2); err != nil {
			return err
		}
		if ptr := reflect.ValueOf(c).Pointer(); ptr != 0 {
			key := compositeVisitKey{ptr: ptr, isMap: true}
			if active != nil {
				if _, cyc := active[key]; cyc {
					return fmt.Errorf("value contains cyclic reference")
				}
			} else {
				active = make(map[compositeVisitKey]struct{}, 4)
			}
			active[key] = struct{}{}
			defer delete(active, key)
		}
		for k, elem := range c {
			if maxTotalBytes > 0 {
				kEst, ok := estimateJSONEscapedStringBytes(k, maxTotalBytes-*totalBytes)
				if !ok {
					return fmt.Errorf("value exceeds max total size %d bytes", maxTotalBytes)
				}
				if err := addBytes(kEst + 2); err != nil {
					return err
				}
			}
			if err := checkCompositeBoundsRec(elem, depth+1, maxDepth, maxNodes, maxTotalBytes, nodes, totalBytes, active); err != nil {
				return err
			}
		}
		return nil
	default:
		return addBytes(32)
	}
}

var errBoundedWriterExceeded = errors.New("output exceeds max size")

type boundedBufferWriter struct {
	buf   bytes.Buffer
	limit int
}

func (w *boundedBufferWriter) Write(p []byte) (int, error) {
	if len(p) > w.limit-w.buf.Len() {
		return 0, errBoundedWriterExceeded
	}
	return w.buf.Write(p)
}

func boundedJSONMarshal(v any, maxBytes int) ([]byte, error) {
	// Allow 1 extra byte for Encoder's trailing newline, then trim it.
	bw := &boundedBufferWriter{limit: maxBytes + 1}
	enc := json.NewEncoder(bw)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	b := bytes.TrimSuffix(bw.buf.Bytes(), []byte("\n"))
	if len(b) > maxBytes {
		return nil, errBoundedWriterExceeded
	}
	return b, nil
}
