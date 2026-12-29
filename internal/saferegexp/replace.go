// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

// Package saferegexp provides memory-bounded regular expression replacement
// helpers matching Go standard library regexp.Regexp.ReplaceAllString semantics.
package saferegexp

import (
	"regexp"
	"regexp/syntax"
	"strings"
	"unicode"
	"unicode/utf8"
	"unsafe"
)

const (
	// DefaultMaxReplaceOutputBytes is the 16 MiB output budget shared by
	// Pipeline v1 and Arbiter v2 replace builtins.
	DefaultMaxReplaceOutputBytes = 16 << 20

	// maxAnchoredIndexTableBytes caps temporary [][]int match-table memory on
	// the anchored subexpression fallback path so patterns like `\b()()()...`
	// cannot trigger multi-hundred-MiB allocations before output checks.
	maxAnchoredIndexTableBytes = 32 << 20

	// maxFastPathMatchSliceBytes caps worst-case transient []int submatch
	// slice allocations when delegating provably output-bounded replacements
	// with capture groups directly to stdlib (*regexp.Regexp).ReplaceAllString.
	maxFastPathMatchSliceBytes = 1 << 20
)

type replaceLimitExceeded struct{}

type templatePart struct {
	literal string
	groups  []int // non-empty for $num / $name references; >1 entries for duplicate named groups
}

type parsedTemplate struct {
	parts           []templatePart
	minLiteralBytes int
	zeroRefs        int
	usesSubexp      bool
}

var zeroGroupRef = []int{0}

// Replacer precomputes template structure and anchor analysis for a compiled
// regular expression and replacement template so repeated ReplaceAllString
// calls avoid per-call template parsing and regexp/syntax AST re-parsing.
// A Replacer is immutable and safe for concurrent use across goroutines.
type Replacer struct {
	re          *regexp.Regexp
	repl        string
	literalRepl string
	emptyRepl   string
	tmpl        parsedTemplate
	fast        replaceFastSpec
	maxRefCount int
	isLiteral   bool
	anchored    bool
}

// NewReplacer compiles a reusable memory-bounded replacer for re and repl.
func NewReplacer(re *regexp.Regexp, repl string) *Replacer {
	if re == nil {
		return nil
	}
	if !strings.Contains(repl, "$") {
		return &Replacer{
			re:          re,
			repl:        repl,
			literalRepl: repl,
			fast:        analyzeLiteralReplaceFast(re.String()),
			isLiteral:   true,
		}
	}

	tmpl := parseReplaceTemplate(re, repl)
	if !tmpl.usesSubexp && tmpl.zeroRefs == 0 {
		return &Replacer{
			re:          re,
			repl:        repl,
			literalRepl: tmpl.concatLiterals(),
			tmpl:        tmpl,
			fast:        analyzeLiteralReplaceFast(re.String()),
			isLiteral:   true,
		}
	}

	refCount := 0
	for _, p := range tmpl.parts {
		if len(p.groups) > 0 {
			refCount++
		}
	}
	r := &Replacer{
		re:          re,
		repl:        repl,
		tmpl:        tmpl,
		maxRefCount: refCount,
	}
	if !tmpl.usesSubexp {
		if tmpl.minLiteralBytes <= DefaultMaxReplaceOutputBytes {
			r.emptyRepl = tmpl.concatLiterals()
		}
	} else {
		r.anchored = hasStartAnchor(re)
	}
	return r
}

// ReplaceAllString applies re.ReplaceAllString(src, repl) while enforcing
// maxBytes output bounds without per-call template or syntax-tree parsing.
func (r *Replacer) ReplaceAllString(src string, maxBytes int) (string, bool) {
	if r == nil || r.re == nil || maxBytes < 0 {
		return "", false
	}

	if r.isLiteral {
		switch r.fast.kind {
		case replaceFastASCIIClass:
			if out, ok, handled := replaceASCIIClass(src, r.fast.asciiMask, r.fast.nonASCII, r.literalRepl, maxBytes); handled {
				return out, ok
			}
		case replaceFastPrefixLiteral:
			if !strings.HasPrefix(src, r.fast.lit) {
				if len(src) > maxBytes {
					return "", false
				}
				return src, true
			}
			outLen := len(src) - len(r.fast.lit) + len(r.literalRepl)
			if outLen > maxBytes {
				return "", false
			}
			if r.literalRepl == "" {
				return src[len(r.fast.lit):], true
			}
			return r.literalRepl + src[len(r.fast.lit):], true
		case replaceFastLiteral:
			if !strings.Contains(src, r.fast.lit) {
				if len(src) > maxBytes {
					return "", false
				}
				return src, true
			}
			if !withinOutputBound(len(src), len(r.literalRepl), 0, maxBytes) {
				n := strings.Count(src, r.fast.lit)
				delta := len(r.literalRepl) - len(r.fast.lit)
				if delta > 0 {
					if len(src) > maxBytes || n > (maxBytes-len(src))/delta {
						return "", false
					}
				}
				if len(src)+n*delta > maxBytes {
					return "", false
				}
			}
			return strings.ReplaceAll(src, r.fast.lit, r.literalRepl), true
		}

		if withinOutputBound(len(src), len(r.literalRepl), 0, maxBytes) {
			if !r.re.MatchString(src) {
				return src, true
			}
			return r.re.ReplaceAllLiteralString(src, r.literalRepl), true
		}
		return boundedReplaceLiteral(r.re, src, r.literalRepl, maxBytes)
	}

	if !r.tmpl.usesSubexp {
		if withinOutputBound(len(src), r.tmpl.minLiteralBytes, r.maxRefCount, maxBytes) {
			if !r.re.MatchString(src) {
				return src, true
			}
			if r.re.NumSubexp() == 0 || matchSliceBudgetOK(len(src), r.re.NumSubexp()) {
				return r.re.ReplaceAllString(src, r.repl), true
			}
		}
		return boundedReplaceZeroRefWithEmpty(r.re, src, r.tmpl, r.emptyRepl, maxBytes)
	}

	if withinOutputBound(len(src), r.tmpl.minLiteralBytes, r.maxRefCount, maxBytes) &&
		matchSliceBudgetOK(len(src), r.re.NumSubexp()) {
		if !r.re.MatchString(src) {
			return src, true
		}
		return r.re.ReplaceAllString(src, r.repl), true
	}

	return boundedReplaceSubexp(r.re, src, r.tmpl, r.anchored, maxBytes)
}

// withinOutputBound reports whether the worst-case output length of
// re.ReplaceAllString(src, repl) is mathematically guaranteed to be <= maxBytes.
// Across M <= srcLen+1 non-overlapping matches of total length L <= srcLen,
// every capture reference ($0/$1/$name) expands to at most that match's length,
// so len(out) <= max(1, maxRefCount)*srcLen + (srcLen+1)*minLit.
func withinOutputBound(srcLen, minLit, maxRefCount, maxBytes int) bool {
	if srcLen < 0 || maxBytes < 0 || minLit < 0 {
		return false
	}
	refMul := maxRefCount
	if refMul < 1 {
		refMul = 1
	}
	if srcLen > maxBytes/refMul {
		return false
	}
	rem := maxBytes - srcLen*refMul
	if minLit == 0 {
		return true
	}
	return srcLen <= rem/minLit-1
}

// matchSliceBudgetOK bounds worst-case transient []int allocations inside
// stdlib (*regexp.Regexp).ReplaceAllString when numSubexp > 0 and repl uses '$'.
func matchSliceBudgetOK(srcLen, numSubexp int) bool {
	if numSubexp <= 0 {
		return true
	}
	perMatch := 2 * (numSubexp + 1) * int(unsafe.Sizeof(int(0)))
	if perMatch <= 0 || perMatch > maxFastPathMatchSliceBytes {
		return false
	}
	return srcLen <= maxFastPathMatchSliceBytes/perMatch-1
}

// BoundedReplaceAllString applies re.ReplaceAllString(src, repl) while
// enforcing a hard maxBytes output budget and avoiding unbounded temporary
// allocations (e.g., [][]int match tables on zero-width regexes or $0/$1
// backreference amplification bombs).
func BoundedReplaceAllString(re *regexp.Regexp, src, repl string, maxBytes int) (string, bool) {
	if re == nil || maxBytes < 0 {
		return "", false
	}

	// Pure literal replacement (no '$' expansion).
	if !strings.Contains(repl, "$") {
		if withinOutputBound(len(src), len(repl), 0, maxBytes) {
			if !re.MatchString(src) {
				return src, true
			}
			return re.ReplaceAllLiteralString(src, repl), true
		}
		return boundedReplaceLiteral(re, src, repl, maxBytes)
	}

	// If src already fits within maxBytes and does not match re, no template
	// expansion can happen, so skip both template parsing and anchor analysis.
	if len(src) <= maxBytes && !re.MatchString(src) {
		return src, true
	}

	tmpl := parseReplaceTemplate(re, repl)

	// No $0 or subexpression references remain (e.g., "$$" or unknown "$foo"):
	// collapse to a constant literal string and use the literal path.
	if !tmpl.usesSubexp && tmpl.zeroRefs == 0 {
		if tmpl.minLiteralBytes > maxBytes {
			if re.MatchString(src) {
				return "", false
			}
			return src, len(src) <= maxBytes
		}
		lit := tmpl.concatLiterals()
		if withinOutputBound(len(src), len(lit), 0, maxBytes) {
			return re.ReplaceAllLiteralString(src, lit), true
		}
		return boundedReplaceLiteral(re, src, lit, maxBytes)
	}

	// Only literals and $0 references: delegate when provably bounded without
	// per-match []int churn, otherwise stream via ReplaceAllStringFunc.
	if !tmpl.usesSubexp {
		if withinOutputBound(len(src), tmpl.minLiteralBytes, tmpl.zeroRefs, maxBytes) &&
			(re.NumSubexp() == 0 || matchSliceBudgetOK(len(src), re.NumSubexp())) {
			return re.ReplaceAllString(src, repl), true
		}
		return boundedReplaceZeroRef(re, src, tmpl, maxBytes)
	}

	refCount := 0
	for _, p := range tmpl.parts {
		if len(p.groups) > 0 {
			refCount++
		}
	}
	if withinOutputBound(len(src), tmpl.minLiteralBytes, refCount, maxBytes) &&
		matchSliceBudgetOK(len(src), re.NumSubexp()) {
		return re.ReplaceAllString(src, repl), true
	}

	return boundedReplaceSubexp(re, src, tmpl, hasStartAnchor(re), maxBytes)
}

func boundedReplaceSubexp(re *regexp.Regexp, src string, tmpl parsedTemplate, anchored bool, maxBytes int) (string, bool) {
	// Subexpression references ($1..$N / $name): pre-check oversized prefix and
	// static template length before matching.
	if len(src) > maxBytes {
		loc := re.FindStringIndex(src)
		if loc == nil || loc[0] > maxBytes {
			return "", false
		}
	}
	if tmpl.minLiteralBytes > maxBytes {
		if re.MatchString(src) {
			return "", false
		}
		return src, len(src) <= maxBytes
	}

	// Patterns without start-context assertions (^, \A, \b, \B) can stream one
	// match at a time via FindStringSubmatchIndex on src[searchPos:] with zero
	// [][]int table allocation and exact stdlib ReplaceAllString semantics.
	if !anchored {
		return boundedReplaceSubexpStreaming(re, src, tmpl, maxBytes)
	}

	// Rare fallback: anchored regex (^, \A, \b, \B) combined with $1..$N.
	// Probe with a <= 1 MiB match table first, then cap total table memory.
	return boundedReplaceSubexpAnchored(re, src, tmpl, maxBytes)
}

func boundedReplaceLiteral(re *regexp.Regexp, src, repl string, maxBytes int) (string, bool) {
	if len(src) > maxBytes {
		loc := re.FindStringIndex(src)
		if loc == nil || loc[0] > maxBytes {
			return "", false
		}
	} else if !re.MatchString(src) {
		return src, true
	}
	if len(repl) > maxBytes {
		if re.MatchString(src) {
			return "", false
		}
		return src, len(src) <= maxBytes
	}
	return boundedReplaceFunc(re, src, maxBytes, func(_ string, remaining int) (string, bool) {
		if len(repl) > remaining {
			return "", false
		}
		return repl, true
	})
}

func boundedReplaceZeroRef(re *regexp.Regexp, src string, tmpl parsedTemplate, maxBytes int) (string, bool) {
	return boundedReplaceZeroRefWithEmpty(re, src, tmpl, "", maxBytes)
}

func boundedReplaceZeroRefWithEmpty(re *regexp.Regexp, src string, tmpl parsedTemplate, emptyRepl string, maxBytes int) (string, bool) {
	if len(src) > maxBytes {
		loc := re.FindStringIndex(src)
		if loc == nil || loc[0] > maxBytes {
			return "", false
		}
	} else if !re.MatchString(src) {
		return src, true
	}
	if tmpl.minLiteralBytes > maxBytes {
		if re.MatchString(src) {
			return "", false
		}
		return src, len(src) <= maxBytes
	}
	if emptyRepl == "" && tmpl.minLiteralBytes > 0 {
		emptyRepl = tmpl.concatLiterals()
	}
	return boundedReplaceFunc(re, src, maxBytes, func(m string, remaining int) (string, bool) {
		if len(m) == 0 {
			if len(emptyRepl) > remaining {
				return "", false
			}
			return emptyRepl, true
		}
		if tmpl.minLiteralBytes > remaining {
			return "", false
		}
		if tmpl.zeroRefs > (remaining-tmpl.minLiteralBytes)/len(m) {
			return "", false
		}
		var b strings.Builder
		b.Grow(tmpl.minLiteralBytes + tmpl.zeroRefs*len(m))
		for _, p := range tmpl.parts {
			if len(p.groups) == 0 {
				b.WriteString(p.literal)
			} else {
				b.WriteString(m)
			}
		}
		return b.String(), true
	})
}

func boundedReplaceFunc(re *regexp.Regexp, src string, maxBytes int, expand func(m string, remaining int) (string, bool)) (out string, ok bool) {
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

	var (
		totalRepl    int
		minUnmatched int
		prevWasEmpty bool
	)
	res := re.ReplaceAllStringFunc(src, func(m string) string {
		// In stdlib regexp.replaceAll, after any zero-length match where repl is
		// invoked, searchPos advances by at least one UTF-8 rune (>= 1 byte).
		// Thus if another match subsequently triggers repl, at least 1 unmatched
		// byte of src has definitely been copied into the output buffer.
		if prevWasEmpty {
			minUnmatched++
		}
		prevWasEmpty = len(m) == 0

		used := totalRepl + minUnmatched
		if used > maxBytes {
			panic(replaceLimitExceeded{})
		}
		rep, valid := expand(m, maxBytes-used)
		if !valid || len(rep) > maxBytes-used {
			panic(replaceLimitExceeded{})
		}
		totalRepl += len(rep)
		return rep
	})
	if len(res) > maxBytes {
		return "", false
	}
	return res, true
}

func boundedReplaceSubexpStreaming(re *regexp.Regexp, src string, tmpl parsedTemplate, maxBytes int) (string, bool) {
	var out strings.Builder
	matched := false
	lastMatchEnd := 0
	searchPos := 0
	endPos := len(src)

	for searchPos <= endPos {
		rel := re.FindStringSubmatchIndex(src[searchPos:])
		if len(rel) == 0 {
			break
		}
		matched = true
		m0 := rel[0] + searchPos
		m1 := rel[1] + searchPos

		litLen := m0 - lastMatchEnd
		if litLen > maxBytes-out.Len() {
			return "", false
		}
		out.WriteString(src[lastMatchEnd:m0])

		// Match stdlib regexp.replaceAll empty-match-after-match semantics.
		if m1 > lastMatchEnd || m0 == 0 {
			if !tmpl.writeMatch(&out, src, rel, searchPos, maxBytes-out.Len()) {
				return "", false
			}
		}
		lastMatchEnd = m1

		_, width := utf8.DecodeRuneInString(src[searchPos:])
		if searchPos+width > m1 {
			searchPos += width
		} else if searchPos+1 > m1 {
			searchPos++
		} else {
			searchPos = m1
		}
	}

	if !matched {
		if len(src) > maxBytes {
			return "", false
		}
		return src, true
	}

	tailLen := len(src) - lastMatchEnd
	if tailLen > maxBytes-out.Len() {
		return "", false
	}
	out.WriteString(src[lastMatchEnd:])
	return out.String(), true
}

func boundedReplaceSubexpAnchored(re *regexp.Regexp, src string, tmpl parsedTemplate, maxBytes int) (string, bool) {
	bytesPerMatch := 2*(re.NumSubexp()+1)*int(unsafe.Sizeof(int(0))) + int(unsafe.Sizeof([]int(nil)))
	if bytesPerMatch <= 0 {
		bytesPerMatch = 64
	}
	probeLimit := max(1024, (1<<20)/bytesPerMatch)

	matches := re.FindAllStringSubmatchIndex(src, probeLimit)
	if len(matches) == 0 {
		if len(src) > maxBytes {
			return "", false
		}
		return src, true
	}

	var out strings.Builder
	lastMatchEnd := 0
	for _, loc := range matches {
		if !applyAnchoredMatch(&out, src, loc, &lastMatchEnd, tmpl, maxBytes) {
			return "", false
		}
	}

	if len(matches) == probeLimit {
		maxMatches := max(probeLimit, maxAnchoredIndexTableBytes/bytesPerMatch)
		if tmpl.minLiteralBytes > 0 {
			// Adjacent empty-match skipping can omit at most every other match,
			// so output cannot stay within maxBytes past 2*(maxBytes/minLiteral+1).
			if limitByLit := 2 * (maxBytes/tmpl.minLiteralBytes + 1); limitByLit < maxMatches {
				maxMatches = max(probeLimit, limitByLit)
			}
		}
		allMatches := re.FindAllStringSubmatchIndex(src, maxMatches+1)
		if len(allMatches) > maxMatches {
			return "", false
		}
		for _, loc := range allMatches[probeLimit:] {
			if !applyAnchoredMatch(&out, src, loc, &lastMatchEnd, tmpl, maxBytes) {
				return "", false
			}
		}
	}

	tailLen := len(src) - lastMatchEnd
	if tailLen > maxBytes-out.Len() {
		return "", false
	}
	out.WriteString(src[lastMatchEnd:])
	return out.String(), true
}

func applyAnchoredMatch(out *strings.Builder, src string, loc []int, lastMatchEnd *int, tmpl parsedTemplate, maxBytes int) bool {
	litLen := loc[0] - *lastMatchEnd
	if litLen > maxBytes-out.Len() {
		return false
	}
	out.WriteString(src[*lastMatchEnd:loc[0]])
	if loc[1] > *lastMatchEnd || loc[0] == 0 {
		if !tmpl.writeMatch(out, src, loc, 0, maxBytes-out.Len()) {
			return false
		}
	}
	*lastMatchEnd = loc[1]
	return true
}

func (t parsedTemplate) concatLiterals() string {
	var b strings.Builder
	b.Grow(t.minLiteralBytes)
	for _, p := range t.parts {
		if len(p.groups) == 0 {
			b.WriteString(p.literal)
		}
	}
	return b.String()
}

func (t parsedTemplate) writeMatch(out *strings.Builder, src string, loc []int, offset, remaining int) bool {
	if t.minLiteralBytes > remaining {
		return false
	}
	for _, p := range t.parts {
		if len(p.groups) == 0 {
			if len(p.literal) > remaining {
				return false
			}
			out.WriteString(p.literal)
			remaining -= len(p.literal)
			continue
		}
		for _, idx := range p.groups {
			if 2*idx+1 < len(loc) && loc[2*idx] >= 0 {
				start := loc[2*idx] + offset
				end := loc[2*idx+1] + offset
				subLen := end - start
				if subLen > remaining {
					return false
				}
				out.WriteString(src[start:end])
				remaining -= subLen
				break
			}
		}
	}
	return true
}

// parseReplaceTemplate parses repl identically to Go stdlib regexp.Regexp.expand.
func parseReplaceTemplate(re *regexp.Regexp, template string) parsedTemplate {
	var (
		res       parsedTemplate
		litSingle string
		litBuf    strings.Builder
		usingBuf  bool
	)
	numSubexp := re.NumSubexp()
	subexpNames := re.SubexpNames()

	appendLit := func(s string) {
		if s == "" {
			return
		}
		res.minLiteralBytes += len(s)
		if usingBuf {
			litBuf.WriteString(s)
			return
		}
		if litSingle == "" {
			litSingle = s
			return
		}
		litBuf.WriteString(litSingle)
		litBuf.WriteString(s)
		litSingle = ""
		usingBuf = true
	}

	flushLit := func() {
		if usingBuf {
			res.parts = append(res.parts, templatePart{literal: litBuf.String()})
			litBuf.Reset()
			usingBuf = false
		} else if litSingle != "" {
			res.parts = append(res.parts, templatePart{literal: litSingle})
			litSingle = ""
		}
	}

	for len(template) > 0 {
		before, after, ok := strings.Cut(template, "$")
		if !ok {
			break
		}
		appendLit(before)
		template = after
		if template != "" && template[0] == '$' {
			appendLit("$")
			template = template[1:]
			continue
		}
		name, num, rest, ok := extractTemplateVar(template)
		if !ok {
			appendLit("$")
			continue
		}
		template = rest
		if num >= 0 {
			if num == 0 {
				flushLit()
				res.parts = append(res.parts, templatePart{groups: zeroGroupRef})
				res.zeroRefs++
			} else if num <= numSubexp {
				flushLit()
				res.parts = append(res.parts, templatePart{groups: []int{num}})
				res.usesSubexp = true
			}
		} else {
			var idxs []int
			for i, namei := range subexpNames {
				if name == namei && i <= numSubexp {
					idxs = append(idxs, i)
				}
			}
			if len(idxs) > 0 {
				flushLit()
				res.parts = append(res.parts, templatePart{groups: idxs})
				res.usesSubexp = true
			}
		}
	}
	appendLit(template)
	flushLit()
	return res
}

// extractTemplateVar matches Go stdlib regexp.extract exactly.
func extractTemplateVar(str string) (name string, num int, rest string, ok bool) {
	if str == "" {
		return
	}
	brace := false
	if str[0] == '{' {
		brace = true
		str = str[1:]
	}
	i := 0
	for i < len(str) {
		r, size := utf8.DecodeRuneInString(str[i:])
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
			break
		}
		i += size
	}
	if i == 0 {
		return
	}
	name = str[:i]
	if brace {
		if i >= len(str) || str[i] != '}' {
			return
		}
		i++
	}

	num = 0
	for j := 0; j < len(name); j++ {
		if name[j] < '0' || '9' < name[j] || num >= 1e8 {
			num = -1
			break
		}
		num = num*10 + int(name[j]) - '0'
	}
	if name[0] == '0' && len(name) > 1 {
		num = -1
	}

	rest = str[i:]
	ok = true
	return
}

func hasStartAnchor(re *regexp.Regexp) bool {
	parsed, err := syntax.Parse(re.String(), syntax.Perl)
	if err != nil {
		return true
	}
	return syntaxHasStartAnchor(parsed)
}

func syntaxHasStartAnchor(re *syntax.Regexp) bool {
	if re == nil {
		return false
	}
	switch re.Op {
	case syntax.OpBeginLine, syntax.OpBeginText, syntax.OpWordBoundary, syntax.OpNoWordBoundary:
		return true
	}
	for _, sub := range re.Sub {
		if syntaxHasStartAnchor(sub) {
			return true
		}
	}
	return false
}
