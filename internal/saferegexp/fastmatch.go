// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package saferegexp

import (
	"regexp"
	"regexp/syntax"
	"strings"
	"unicode"
	"unicode/utf8"
)

// asciiBitmap is a 128-bit set for ASCII bytes 0x00..0x7F.
// Bytes >= 0x80 always return false from has().
type asciiBitmap [2]uint64

func (b *asciiBitmap) set(ch byte) {
	if ch < 0x80 {
		b[ch>>6] |= uint64(1) << (ch & 63)
	}
}

func (b *asciiBitmap) setRange(lo, hi rune) {
	if lo < 0 {
		lo = 0
	}
	if hi > 0x7f {
		hi = 0x7f
	}
	for r := lo; r <= hi; r++ {
		b[r>>6] |= uint64(1) << (uint(r) & 63)
	}
}

func (b asciiBitmap) has(ch byte) bool {
	return ch < 0x80 && (b[ch>>6]&(uint64(1)<<(ch&63))) != 0
}

// strictASCIIClass builds an asciiBitmap for a syntax.OpCharClass only if every
// matched rune is strictly ASCII (<= 0x7F). Because no rune >= 0x80 can match,
// checking bm.has(byte) is 100% RE2-equivalent on all valid and invalid UTF-8.
func strictASCIIClass(runes []rune) (asciiBitmap, bool) {
	if len(runes) == 0 || len(runes)%2 != 0 {
		return asciiBitmap{}, false
	}
	var bm asciiBitmap
	for i := 0; i < len(runes); i += 2 {
		lo, hi := runes[i], runes[i+1]
		if lo < 0 || hi > 0x7f || lo > hi {
			return asciiBitmap{}, false
		}
		bm.setRange(lo, hi)
	}
	return bm, true
}

type nonASCIIClassMode uint8

const (
	nonASCIIMixed nonASCIIClassMode = iota
	nonASCIINone                    // no rune >= 0x80 matches (e.g., [0-9], [A-Za-z])
	nonASCIIAll                     // every rune in [0x80, MaxRune] matches (e.g., [^A-Za-z0-9_])
)

// asciiClassView builds an asciiBitmap of the ASCII subset (0x00..0x7F) matched
// by a syntax.OpCharClass and classifies how runes >= 0x80 behave so both
// positive ASCII classes ([0-9]) and negated ASCII classes ([^A-Za-z0-9_])
// handle multi-byte UTF-8 (e.g. CJK) and invalid UTF-8 directly without falling
// back to stdlib regexp.
func asciiClassView(runes []rune) (asciiBitmap, nonASCIIClassMode, bool) {
	if len(runes) == 0 || len(runes)%2 != 0 {
		return asciiBitmap{}, nonASCIIMixed, false
	}
	var bm asciiBitmap
	anyHigh := false
	highCover := rune(0x80)
	highAll := true
	for i := 0; i < len(runes); i += 2 {
		lo, hi := runes[i], runes[i+1]
		if lo > hi {
			return asciiBitmap{}, nonASCIIMixed, false
		}
		if lo <= 0x7f {
			bm.setRange(lo, hi)
		}
		if hi >= 0x80 {
			anyHigh = true
			if lo > highCover {
				highAll = false
			} else if hi >= highCover {
				highCover = hi + 1
			}
		}
	}
	if !anyHigh {
		return bm, nonASCIINone, true
	}
	if highAll && highCover > unicode.MaxRune {
		return bm, nonASCIIAll, true
	}
	return bm, nonASCIIMixed, true
}

func isPureASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func isPureASCIIRunes(rs []rune) bool {
	for _, r := range rs {
		if r < 0 || r >= 0x80 {
			return false
		}
	}
	return true
}

// byteSafeLiteral reports whether every rune in rs can be safely matched via
// UTF-8 byte operations without diverging from Go regexp's rune-level semantics:
//   - U+FFFD matches invalid UTF-8 bytes via DecodeRuneInString, which byte-level
//     string searches do not match.
//   - Escaped surrogates (0xD800..0xDFFF) become U+FFFD under string(rs), which
//     would cause false positives on inputs containing U+FFFD.
func byteSafeLiteral(rs []rune) bool {
	for _, r := range rs {
		if r == utf8.RuneError || !utf8.ValidRune(r) {
			return false
		}
	}
	return true
}

func toLowerASCII(s string) (lower string, hasUnicodeFold bool) {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch >= 'A' && ch <= 'Z' {
			ch += 'a' - 'A'
		}
		if ch == 'k' || ch == 's' {
			// Unicode U+212A (Kelvin) folds to 'k', U+017F (long s) folds to 's'.
			hasUnicodeFold = true
		}
		b.WriteByte(ch)
	}
	return b.String(), hasUnicodeFold
}

func unwrapCaptures(re *syntax.Regexp) *syntax.Regexp {
	for re != nil && re.Op == syntax.OpCapture && len(re.Sub) == 1 {
		re = re.Sub[0]
	}
	return re
}

type matchKind uint8

const (
	matchRegexp matchKind = iota
	matchLitContains
	matchLitPrefix
	matchLitSuffix
	matchLitExact
	matchLitExactFoldASCII
	matchLitPrefixFoldASCII
	matchLinePrefix
	matchLinePrefixFoldASCII
	matchClassASCII
	matchClassIncludingHigh
	matchAltExact
	matchAltPrefix
	matchAltExactFoldASCII
	matchAltPrefixFoldASCII
	matchASCIIClassSeq
)

const (
	maxFastAltBranches = 16
	maxFastFixedSteps  = 64
)

// Matcher wraps a compiled *regexp.Regexp with compile-time syntax.Parse AST
// fast paths that are mathematically equivalent to Go's regexp.Regexp.MatchString
// while avoiding NFA/backtrack overhead for common literal, alternation, and
// anchored ASCII character-class patterns.
// A Matcher is immutable and safe for concurrent use across goroutines.
type Matcher struct {
	re *regexp.Regexp

	kind           matchKind
	lit            string
	prefix         string
	suffix         string
	alts           []string
	hasUnicodeFold bool

	fixedSteps []asciiBitmap
	classMask  asciiBitmap
	hasTail    bool
	tailMin    int
}

// NewMatcher builds an immutable Matcher for pattern and its compiled regexp.
func NewMatcher(pattern string, re *regexp.Regexp) *Matcher {
	m := &Matcher{re: re, kind: matchRegexp}
	if re == nil {
		return m
	}
	parsed, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return m
	}
	root := unwrapCaptures(parsed.Simplify())
	if root == nil {
		return m
	}

	if m.tryCompileSingleCharClass(root) {
		return m
	}
	if m.tryCompileLiteral(root) {
		return m
	}
	if m.tryCompileLinePrefixLiteral(root) {
		return m
	}
	if m.tryCompileAnchoredAlternation(root) {
		return m
	}
	if m.tryCompileASCIIClassSeq(root) {
		return m
	}
	return m
}

// Regexp returns the underlying compiled *regexp.Regexp.
func (m *Matcher) Regexp() *regexp.Regexp {
	if m == nil {
		return nil
	}
	return m.re
}

// MatchString reports whether s contains any match of the regular expression.
func (m *Matcher) MatchString(s string) bool {
	if m == nil || m.re == nil {
		return false
	}
	switch m.kind {
	case matchLitContains:
		return strings.Contains(s, m.lit)
	case matchLitPrefix:
		return strings.HasPrefix(s, m.lit)
	case matchLitSuffix:
		return strings.HasSuffix(s, m.lit)
	case matchLitExact:
		return s == m.lit
	case matchLitExactFoldASCII:
		return matchExactFoldASCII(s, m.lit, m.hasUnicodeFold, m.re)
	case matchLitPrefixFoldASCII:
		return matchPrefixFoldASCII(s, m.lit, m.hasUnicodeFold, m.re)
	case matchLinePrefix:
		return strings.HasPrefix(s, m.lit) || strings.Contains(s, m.prefix)
	case matchLinePrefixFoldASCII:
		return m.matchLinePrefixFoldASCIIStr(s)
	case matchClassASCII:
		for i := 0; i < len(s); i++ {
			if m.classMask.has(s[i]) {
				return true
			}
		}
		return false
	case matchClassIncludingHigh:
		for i := 0; i < len(s); i++ {
			if s[i] >= utf8.RuneSelf || m.classMask.has(s[i]) {
				return true
			}
		}
		return false
	case matchAltExact:
		return m.matchAltExactStr(s)
	case matchAltPrefix:
		return m.matchAltPrefixStr(s)
	case matchAltExactFoldASCII:
		return m.matchAltExactFoldASCIIStr(s)
	case matchAltPrefixFoldASCII:
		return m.matchAltPrefixFoldASCIIStr(s)
	case matchASCIIClassSeq:
		return m.matchASCIIClassSeqStr(s)
	default:
		return m.re.MatchString(s)
	}
}

func matchExactFoldASCII(s, lowerLit string, hasUnicodeFold bool, fallback *regexp.Regexp) bool {
	if len(s) == len(lowerLit) {
		for i := 0; i < len(s); i++ {
			ch := s[i]
			if ch >= 0x80 {
				if hasUnicodeFold {
					return fallback.MatchString(s)
				}
				return false
			}
			if ch >= 'A' && ch <= 'Z' {
				ch += 'a' - 'A'
			}
			if ch != lowerLit[i] {
				return false
			}
		}
		return true
	}
	if !hasUnicodeFold {
		return false
	}
	if !isPureASCII(s) {
		return fallback.MatchString(s)
	}
	return false
}

func matchPrefixFoldASCII(s, lowerLit string, hasUnicodeFold bool, fallback *regexp.Regexp) bool {
	if len(s) < len(lowerLit) {
		// U+212A (3 bytes) and U+017F (2 bytes) are both wider than 1 ASCII byte,
		// so a matching UTF-8 string can never be shorter than len(lowerLit).
		return false
	}
	for i := 0; i < len(lowerLit); i++ {
		ch := s[i]
		if ch >= 0x80 {
			if hasUnicodeFold {
				return fallback.MatchString(s)
			}
			return false
		}
		if ch >= 'A' && ch <= 'Z' {
			ch += 'a' - 'A'
		}
		if ch != lowerLit[i] {
			return false
		}
	}
	return true
}

type foldPrefixOutcome uint8

const (
	foldMismatch foldPrefixOutcome = iota
	foldMatch
	foldNeedFallback
)

func comparePrefixFoldASCII(s, lowerLit string, hasUnicodeFold bool) foldPrefixOutcome {
	if len(s) < len(lowerLit) {
		return foldMismatch
	}
	for i := 0; i < len(lowerLit); i++ {
		ch := s[i]
		if ch >= utf8.RuneSelf {
			if hasUnicodeFold {
				return foldNeedFallback
			}
			return foldMismatch
		}
		if ch >= 'A' && ch <= 'Z' {
			ch += 'a' - 'A'
		}
		if ch != lowerLit[i] {
			return foldMismatch
		}
	}
	return foldMatch
}

func (m *Matcher) matchLinePrefixFoldASCIIStr(s string) bool {
	for {
		switch comparePrefixFoldASCII(s, m.lit, m.hasUnicodeFold) {
		case foldMatch:
			return true
		case foldNeedFallback:
			// Fallback at most once on the remaining line-start suffix to
			// guarantee O(len(s)) worst-case time on repeated non-ASCII lines.
			return m.re.MatchString(s)
		}
		nl := strings.IndexByte(s, '\n')
		if nl < 0 {
			return false
		}
		s = s[nl+1:]
	}
}

func (m *Matcher) matchAltExactStr(s string) bool {
	minLen := len(m.prefix) + len(m.suffix)
	if len(s) < minLen || !strings.HasPrefix(s, m.prefix) || !strings.HasSuffix(s, m.suffix) {
		return false
	}
	mid := s[len(m.prefix) : len(s)-len(m.suffix)]
	for _, alt := range m.alts {
		if mid == alt {
			return true
		}
	}
	return false
}

func (m *Matcher) matchAltPrefixStr(s string) bool {
	if !strings.HasPrefix(s, m.prefix) {
		return false
	}
	rest := s[len(m.prefix):]
	for _, alt := range m.alts {
		if strings.HasPrefix(rest, alt) && strings.HasPrefix(rest[len(alt):], m.suffix) {
			return true
		}
	}
	return false
}

func (m *Matcher) matchAltExactFoldASCIIStr(s string) bool {
	if !isPureASCII(s) {
		if m.hasUnicodeFold {
			return m.re.MatchString(s)
		}
		return false
	}
	minLen := len(m.prefix) + len(m.suffix)
	if len(s) < minLen {
		return false
	}
	if !equalFoldASCIIBytes(s[:len(m.prefix)], m.prefix) ||
		!equalFoldASCIIBytes(s[len(s)-len(m.suffix):], m.suffix) {
		return false
	}
	mid := s[len(m.prefix) : len(s)-len(m.suffix)]
	for _, alt := range m.alts {
		if len(mid) == len(alt) && equalFoldASCIIBytes(mid, alt) {
			return true
		}
	}
	return false
}

func (m *Matcher) matchAltPrefixFoldASCIIStr(s string) bool {
	if len(s) < len(m.prefix)+len(m.suffix) {
		return false
	}
	for i := 0; i < len(m.prefix); i++ {
		ch := s[i]
		if ch >= 0x80 {
			if m.hasUnicodeFold {
				return m.re.MatchString(s)
			}
			return false
		}
		if ch >= 'A' && ch <= 'Z' {
			ch += 'a' - 'A'
		}
		if ch != m.prefix[i] {
			return false
		}
	}
	rest := s[len(m.prefix):]
	// Check prefix of rest against ASCII alts; fall back if any non-ASCII appears in checked range.
	for _, alt := range m.alts {
		need := len(alt) + len(m.suffix)
		if len(rest) < need {
			continue
		}
		ok := true
		for i := 0; i < len(alt); i++ {
			ch := rest[i]
			if ch >= 0x80 {
				if m.hasUnicodeFold {
					return m.re.MatchString(s)
				}
				ok = false
				break
			}
			if ch >= 'A' && ch <= 'Z' {
				ch += 'a' - 'A'
			}
			if ch != alt[i] {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		suf := rest[len(alt) : len(alt)+len(m.suffix)]
		for i := 0; i < len(m.suffix); i++ {
			ch := suf[i]
			if ch >= 0x80 {
				if m.hasUnicodeFold {
					return m.re.MatchString(s)
				}
				ok = false
				break
			}
			if ch >= 'A' && ch <= 'Z' {
				ch += 'a' - 'A'
			}
			if ch != m.suffix[i] {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	if m.hasUnicodeFold && !isPureASCII(rest) {
		return m.re.MatchString(s)
	}
	return false
}

func equalFoldASCIIBytes(s, lowerLit string) bool {
	if len(s) != len(lowerLit) {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch >= 'A' && ch <= 'Z' {
			ch += 'a' - 'A'
		}
		if ch != lowerLit[i] {
			return false
		}
	}
	return true
}

func (m *Matcher) matchASCIIClassSeqStr(s string) bool {
	fixedLen := len(m.fixedSteps)
	if m.hasTail {
		if len(s) < fixedLen+m.tailMin {
			return false
		}
	} else if len(s) != fixedLen {
		return false
	}
	for i := 0; i < fixedLen; i++ {
		if !m.fixedSteps[i].has(s[i]) {
			return false
		}
	}
	if m.hasTail {
		for i := fixedLen; i < len(s); i++ {
			if !m.classMask.has(s[i]) {
				return false
			}
		}
	}
	return true
}

// flattenConcat flattens nested OpConcat and unwraps OpCapture wrappers.
func flattenConcat(re *syntax.Regexp) []*syntax.Regexp {
	re = unwrapCaptures(re)
	if re == nil {
		return nil
	}
	if re.Op != syntax.OpConcat {
		return []*syntax.Regexp{re}
	}
	var out []*syntax.Regexp
	for _, sub := range re.Sub {
		out = append(out, flattenConcat(sub)...)
	}
	return out
}

func (m *Matcher) tryCompileSingleCharClass(root *syntax.Regexp) bool {
	if root.Op != syntax.OpCharClass {
		return false
	}
	bm, mode, ok := asciiClassView(root.Rune)
	if !ok || mode == nonASCIIMixed {
		return false
	}
	m.classMask = bm
	if mode == nonASCIIAll {
		m.kind = matchClassIncludingHigh
	} else {
		m.kind = matchClassASCII
	}
	return true
}

func (m *Matcher) tryCompileLiteral(root *syntax.Regexp) bool {
	parts := flattenConcat(root)
	if len(parts) == 0 {
		return false
	}
	hasBegin, hasEnd := false, false
	if parts[0].Op == syntax.OpBeginText {
		hasBegin = true
		parts = parts[1:]
	}
	if len(parts) > 0 && parts[len(parts)-1].Op == syntax.OpEndText {
		hasEnd = true
		parts = parts[:len(parts)-1]
	}
	if len(parts) == 0 {
		return false
	}

	// Merge contiguous OpLiteral parts with uniform FoldCase flag.
	fold := parts[0].Flags&syntax.FoldCase != 0
	var b strings.Builder
	for _, p := range parts {
		if p.Op != syntax.OpLiteral {
			return false
		}
		if (p.Flags&syntax.FoldCase != 0) != fold {
			return false
		}
		if fold && !isPureASCIIRunes(p.Rune) {
			return false
		}
		if !byteSafeLiteral(p.Rune) {
			return false
		}
		b.WriteString(string(p.Rune))
	}
	lit := b.String()
	if lit == "" {
		return false
	}

	if !fold {
		m.lit = lit
		switch {
		case hasBegin && hasEnd:
			m.kind = matchLitExact
		case hasBegin:
			m.kind = matchLitPrefix
		case hasEnd:
			m.kind = matchLitSuffix
		default:
			m.kind = matchLitContains
		}
		return true
	}

	// FoldCase ASCII literal: specialize ^lit$ and ^lit.
	lower, hasUniFold := toLowerASCII(lit)
	switch {
	case hasBegin && hasEnd:
		m.kind = matchLitExactFoldASCII
		m.lit = lower
		m.hasUnicodeFold = hasUniFold
		return true
	case hasBegin:
		m.kind = matchLitPrefixFoldASCII
		m.lit = lower
		m.hasUnicodeFold = hasUniFold
		return true
	default:
		return false
	}
}

// tryCompileLinePrefixLiteral specializes strictly (?m)^lit (OpBeginLine
// followed only by uniform-fold OpLiteral nodes, with no end anchor).
func (m *Matcher) tryCompileLinePrefixLiteral(root *syntax.Regexp) bool {
	parts := flattenConcat(root)
	if len(parts) < 2 || parts[0].Op != syntax.OpBeginLine {
		return false
	}
	parts = parts[1:]

	fold := parts[0].Flags&syntax.FoldCase != 0
	var b strings.Builder
	for _, p := range parts {
		if p.Op != syntax.OpLiteral {
			return false
		}
		if (p.Flags&syntax.FoldCase != 0) != fold {
			return false
		}
		if fold && !isPureASCIIRunes(p.Rune) {
			return false
		}
		if !byteSafeLiteral(p.Rune) {
			return false
		}
		b.WriteString(string(p.Rune))
	}
	lit := b.String()
	if lit == "" {
		return false
	}

	if !fold {
		// Precompute "\n"+lit once and share backing storage with m.lit.
		m.prefix = "\n" + lit
		m.lit = m.prefix[1:]
		m.kind = matchLinePrefix
		return true
	}
	// Exclude embedded LF from folded line-prefix specialization to avoid
	// repeated overlapping prefix scans across lines.
	if strings.IndexByte(lit, '\n') >= 0 {
		return false
	}
	lower, hasUniFold := toLowerASCII(lit)
	m.lit = lower
	m.hasUnicodeFold = hasUniFold
	m.kind = matchLinePrefixFoldASCII
	return true
}

func (m *Matcher) tryCompileAnchoredAlternation(root *syntax.Regexp) bool {
	parts := flattenConcat(root)
	if len(parts) < 2 || parts[0].Op != syntax.OpBeginText {
		return false
	}
	parts = parts[1:]
	hasEnd := false
	if len(parts) > 0 && parts[len(parts)-1].Op == syntax.OpEndText {
		hasEnd = true
		parts = parts[:len(parts)-1]
	}
	if len(parts) == 0 {
		return false
	}

	altIdx := -1
	for i, p := range parts {
		if p.Op == syntax.OpAlternate {
			if altIdx >= 0 {
				return false
			}
			altIdx = i
		}
	}
	if altIdx < 0 {
		return false
	}

	altNode := parts[altIdx]
	if len(altNode.Sub) == 0 || len(altNode.Sub) > maxFastAltBranches {
		return false
	}

	// Determine whether all literals share the same FoldCase setting.
	foldSet := false
	fold := false
	extractLit := func(nodes []*syntax.Regexp) (string, bool) {
		var b strings.Builder
		for _, n := range nodes {
			if n.Op != syntax.OpLiteral {
				return "", false
			}
			nFold := n.Flags&syntax.FoldCase != 0
			if !foldSet {
				fold = nFold
				foldSet = true
			} else if nFold != fold {
				return "", false
			}
			if fold && !isPureASCIIRunes(n.Rune) {
				return "", false
			}
			if !byteSafeLiteral(n.Rune) {
				return "", false
			}
			b.WriteString(string(n.Rune))
		}
		return b.String(), true
	}

	prefix, ok := extractLit(parts[:altIdx])
	if !ok {
		return false
	}
	suffix, ok := extractLit(parts[altIdx+1:])
	if !ok {
		return false
	}

	alts := make([]string, 0, len(altNode.Sub))
	for _, branch := range altNode.Sub {
		bParts := flattenConcat(branch)
		if len(bParts) == 0 {
			return false
		}
		bLit, ok := extractLit(bParts)
		if !ok {
			return false
		}
		alts = append(alts, bLit)
	}

	if !fold {
		m.prefix = prefix
		m.suffix = suffix
		m.alts = alts
		if hasEnd {
			m.kind = matchAltExact
		} else {
			m.kind = matchAltPrefix
		}
		return true
	}

	// FoldCase pure-ASCII alternation.
	var hasUniFold bool
	pLow, u1 := toLowerASCII(prefix)
	sLow, u2 := toLowerASCII(suffix)
	hasUniFold = u1 || u2
	lowAlts := make([]string, len(alts))
	for i, a := range alts {
		aLow, ua := toLowerASCII(a)
		lowAlts[i] = aLow
		hasUniFold = hasUniFold || ua
	}
	m.prefix = pLow
	m.suffix = sLow
	m.alts = lowAlts
	m.hasUnicodeFold = hasUniFold
	if hasEnd {
		m.kind = matchAltExactFoldASCII
	} else {
		m.kind = matchAltPrefixFoldASCII
	}
	return true
}

func (m *Matcher) tryCompileASCIIClassSeq(root *syntax.Regexp) bool {
	parts := flattenConcat(root)
	if len(parts) < 3 || parts[0].Op != syntax.OpBeginText || parts[len(parts)-1].Op != syntax.OpEndText {
		return false
	}
	inner := parts[1 : len(parts)-1]

	fixed := make([]asciiBitmap, 0, len(inner))
	hasTail := false
	var tailMask asciiBitmap
	tailMin := 0

	for i, p := range inner {
		isLast := i == len(inner)-1
		switch p.Op {
		case syntax.OpLiteral:
			if p.Flags&syntax.FoldCase != 0 || !isPureASCIIRunes(p.Rune) {
				return false
			}
			for _, r := range p.Rune {
				if len(fixed) >= maxFastFixedSteps {
					return false
				}
				var bm asciiBitmap
				bm.set(byte(r))
				fixed = append(fixed, bm)
			}
		case syntax.OpCharClass:
			bm, ok := strictASCIIClass(p.Rune)
			if !ok || len(fixed) >= maxFastFixedSteps {
				return false
			}
			fixed = append(fixed, bm)
		case syntax.OpStar, syntax.OpPlus:
			if !isLast || len(p.Sub) != 1 {
				return false
			}
			sub := unwrapCaptures(p.Sub[0])
			var bm asciiBitmap
			var ok bool
			switch sub.Op {
			case syntax.OpCharClass:
				bm, ok = strictASCIIClass(sub.Rune)
			case syntax.OpLiteral:
				if sub.Flags&syntax.FoldCase == 0 && len(sub.Rune) == 1 && sub.Rune[0] >= 0 && sub.Rune[0] <= 0x7f {
					bm.set(byte(sub.Rune[0]))
					ok = true
				}
			}
			if !ok {
				return false
			}
			hasTail = true
			tailMask = bm
			if p.Op == syntax.OpPlus {
				tailMin = 1
			}
		default:
			return false
		}
	}

	if len(fixed) == 0 && !hasTail {
		return false
	}
	m.kind = matchASCIIClassSeq
	m.fixedSteps = fixed
	m.hasTail = hasTail
	m.classMask = tailMask
	m.tailMin = tailMin
	return true
}

// ---- Compile-time fast-path analysis for literal Replacer ----

type replaceFastKind uint8

const (
	replaceFastNone replaceFastKind = iota
	replaceFastLiteral
	replaceFastPrefixLiteral
	replaceFastASCIIClass
)

type replaceFastSpec struct {
	kind      replaceFastKind
	lit       string
	asciiMask asciiBitmap
	nonASCII  nonASCIIClassMode
}

func analyzeLiteralReplaceFast(pattern string) replaceFastSpec {
	parsed, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return replaceFastSpec{}
	}
	root := unwrapCaptures(parsed.Simplify())
	if root == nil {
		return replaceFastSpec{}
	}

	parts := flattenConcat(root)
	if len(parts) == 0 {
		return replaceFastSpec{}
	}

	// Single OpCharClass (e.g., [^A-Za-z0-9_], [0-9], [A-Z]).
	if len(parts) == 1 && parts[0].Op == syntax.OpCharClass {
		if bm, nonASCII, ok := asciiClassView(parts[0].Rune); ok {
			return replaceFastSpec{
				kind:      replaceFastASCIIClass,
				asciiMask: bm,
				nonASCII:  nonASCII,
			}
		}
		return replaceFastSpec{}
	}

	// Anchored prefix literal: ^lit (non-FoldCase, non-empty).
	hasBegin := false
	if parts[0].Op == syntax.OpBeginText {
		hasBegin = true
		parts = parts[1:]
	}
	if len(parts) == 0 {
		return replaceFastSpec{}
	}

	var b strings.Builder
	for _, p := range parts {
		if p.Op != syntax.OpLiteral || p.Flags&syntax.FoldCase != 0 || !byteSafeLiteral(p.Rune) {
			return replaceFastSpec{}
		}
		b.WriteString(string(p.Rune))
	}
	lit := b.String()
	if lit == "" {
		return replaceFastSpec{}
	}
	if hasBegin {
		return replaceFastSpec{
			kind: replaceFastPrefixLiteral,
			lit:  lit,
		}
	}
	return replaceFastSpec{
		kind: replaceFastLiteral,
		lit:  lit,
	}
}

func replaceASCIIClass(src string, mask asciiBitmap, nonASCII nonASCIIClassMode, repl string, maxBytes int) (out string, withinLimit bool, handled bool) {
	first := -1
	matches := 0
	matchedBytes := 0
	hasHighByte := false
	for i := 0; i < len(src); {
		ch := src[i]
		if ch < 0x80 {
			if mask.has(ch) {
				if first < 0 {
					first = i
				}
				matches++
				matchedBytes++
			}
			i++
			continue
		}
		if nonASCII == nonASCIIMixed {
			// Mixed Unicode class (e.g. \p{Han}): fall back to stdlib regexp.
			return "", true, false
		}
		hasHighByte = true
		_, width := utf8.DecodeRuneInString(src[i:])
		if nonASCII == nonASCIIAll {
			if first < 0 {
				first = i
			}
			matches++
			matchedBytes += width
		}
		i += width
	}
	if matches == 0 {
		if len(src) > maxBytes {
			return "", false, true
		}
		return src, true, true
	}

	unmatchedBytes := len(src) - matchedBytes
	if unmatchedBytes > maxBytes {
		return "", false, true
	}
	replLen := len(repl)
	rem := maxBytes - unmatchedBytes
	if replLen > 0 && matches > rem/replLen {
		return "", false, true
	}
	outLen := unmatchedBytes + matches*replLen

	var b strings.Builder
	b.Grow(outLen)
	b.WriteString(src[:first])
	if !hasHighByte {
		if replLen == 1 {
			rb := repl[0]
			for i := first; i < len(src); i++ {
				ch := src[i]
				if mask.has(ch) {
					b.WriteByte(rb)
				} else {
					b.WriteByte(ch)
				}
			}
		} else {
			last := first
			for i := first; i < len(src); i++ {
				if mask.has(src[i]) {
					if i > last {
						b.WriteString(src[last:i])
					}
					if replLen > 0 {
						b.WriteString(repl)
					}
					last = i + 1
				}
			}
			if last < len(src) {
				b.WriteString(src[last:])
			}
		}
		return b.String(), true, true
	}

	// UTF-8 path (e.g. CJK / emoji / invalid UTF-8) with uniform non-ASCII class.
	last := first
	for i := first; i < len(src); {
		ch := src[i]
		if ch < 0x80 {
			if mask.has(ch) {
				if i > last {
					b.WriteString(src[last:i])
				}
				if replLen > 0 {
					b.WriteString(repl)
				}
				last = i + 1
			}
			i++
			continue
		}
		_, width := utf8.DecodeRuneInString(src[i:])
		if nonASCII == nonASCIIAll {
			if i > last {
				b.WriteString(src[last:i])
			}
			if replLen > 0 {
				b.WriteString(repl)
			}
			last = i + width
		}
		i += width
	}
	if last < len(src) {
		b.WriteString(src[last:])
	}
	return b.String(), true, true
}
