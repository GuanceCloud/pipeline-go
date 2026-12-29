// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package saferegexp

import (
	"math/rand"
	"regexp"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// TestUnicodeSimpleFoldASCIIExhaustive exhaustively verifies across all
// 1,114,112 Unicode code points (0..MaxRune) that the ONLY ASCII characters
// reachable via unicode.SimpleFold from any non-ASCII rune (>= 0x80) are
// 'K'/'k' (via U+212A) and 'S'/'s' (via U+017F). This proves the soundness of
// toLowerASCII's hasUnicodeFold flag for the current Go/Unicode runtime.
func TestUnicodeSimpleFoldASCIIExhaustive(t *testing.T) {
	reachableASCII := map[rune][]rune{}
	for r := rune(0x80); r <= unicode.MaxRune; r++ {
		if !utf8.ValidRune(r) {
			continue
		}
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < 0x80 {
				reachableASCII[f] = append(reachableASCII[f], r)
			}
		}
	}
	want := map[rune]bool{'K': true, 'k': true, 'S': true, 's': true}
	for a, sources := range reachableASCII {
		if !want[a] {
			t.Errorf("unexpected ASCII rune %q (0x%X) reachable via SimpleFold from non-ASCII %U", a, a, sources)
		}
	}
	for a := range want {
		if len(reachableASCII[a]) == 0 {
			t.Errorf("expected ASCII rune %q to be reachable from non-ASCII SimpleFold", a)
		}
	}
}

// TestRuneErrorAndInvalidUTF8Parity verifies that literal patterns containing
// U+FFFD fall back to stdlib regexp (since stdlib decodes invalid UTF-8 bytes
// as U+FFFD), while all other fast paths match stdlib identically on invalid
// UTF-8 (lone continuation bytes, overlong encodings, truncated sequences,
// UTF-16 surrogates, >U+10FFFF).
func TestRuneErrorAndInvalidUTF8Parity(t *testing.T) {
	patterns := []string{
		"\ufffd",
		"^\ufffd",
		"\ufffd$",
		"^\ufffd$",
		"^(\ufffd|ok)$",
		"^(\ufffd|ok)",
		"a\ufffdb",
		"[^A-Za-z0-9_]",
		"[0-9]",
		"[^\x00-\x7f]",
		"[\x00-\x7f]",
		`^[a-z_][a-z0-9_]*$`,
		`(?i)^traceid$`,
		`(?i)^skytid$`,
		`(?i)^key$`,
		`(?i)^prefix_(alpha|sky|key)_`,
		"总耗时",
		"^总耗时",
		"总耗时$",
		"^总耗时$",
	}
	inputs := []string{
		"",
		"\xff",
		"\xfe\xff",
		"\x80",             // lone continuation byte
		"\xbf",             // lone continuation byte
		"\xc0\xaf",         // overlong '/'
		"\xc0\x80",         // overlong NUL
		"\xe2\x84",         // truncated U+212A
		"\xed\xa0\x80",     // UTF-16 surrogate
		"\xf4\x90\x80\x80", // > U+10FFFF
		"\ufffd",
		"a\xffb",
		"a\ufffdb",
		"\xff总耗时\xfe",
		"总耗时",
		"\x80总耗时",
		"总耗时\xbf",
		"vip等级\xff-123",
		"\u212Aey",
		"\u017Fkytid",
		"prefix_\u017Fky_x",
		"prefix_\u212Aey_x",
		"ok",
	}

	for _, pat := range patterns {
		re := regexp.MustCompile(pat)
		m := NewMatcher(pat, re)
		for _, s := range inputs {
			if got, want := m.MatchString(s), re.MatchString(s); got != want {
				t.Errorf("Matcher(%q, kind=%d) on %q: got %v, want %v", pat, m.kind, s, got, want)
			}
			for _, repl := range []string{"", "_", "XX", "$$"} {
				r := NewReplacer(re, repl)
				wantR := re.ReplaceAllString(s, repl)
				gotR, ok := r.ReplaceAllString(s, DefaultMaxReplaceOutputBytes)
				if !ok || gotR != wantR {
					t.Errorf("Replacer(%q, repl=%q, fast=%d) on %q: got (%q,%v), want %q",
						pat, repl, r.fast.kind, s, gotR, ok, wantR)
				}
			}
		}
	}
}

// TestRandomizedDifferentialParity stresses Matcher and Replacer against Go's
// stdlib regexp across thousands of randomly generated regex ASTs and valid /
// invalid UTF-8 / CJK / Unicode-fold inputs, including tight maxBytes bounds.
func TestRandomizedDifferentialParity(t *testing.T) {
	rng := rand.New(rand.NewSource(20261229))

	atoms := []string{
		"a", "k", "s", "K", "S", "0", "_", "-", ".", "总", "耗时", "😀", "\ufffd", `\x{D800}`,
		"[a-z]", "[a-z_]", "[A-Za-z0-9_]", "[^A-Za-z0-9_]", "[0-9]", "[^0-9]",
		`[\x00-\x7f]`, `[^\x00-\x7f]`, `[\x80-\xff]`, "[a-f0-9]", `[^\x{4e00}]`,
		`\p{Han}`, `\s`, `\S`, `\d`, `\D`, `\w`, `\W`, `\b`, `\B`, `(?-i:a)`, `(?i:k)`,
	}
	flags := []string{"", "(?i)", "(?m)", "(?s)", "(?U)", "(?im)", "(?is)"}
	anchorsL := []string{"", "^", `\A`, "^^"}
	anchorsR := []string{"", "$", `\z`, "$$"}
	quants := []string{"", "*", "+", "?", "{2}", "{0,2}", "{1,3}"}

	genPattern := func() string {
		f := flags[rng.Intn(len(flags))]
		al := anchorsL[rng.Intn(len(anchorsL))]
		ar := anchorsR[rng.Intn(len(anchorsR))]
		switch rng.Intn(4) {
		case 0:
			n := 1 + rng.Intn(4)
			p := f + al
			for i := 0; i < n; i++ {
				p += atoms[rng.Intn(len(atoms))] + quants[rng.Intn(len(quants))]
			}
			return p + ar
		case 1:
			n := 1 + rng.Intn(4)
			p := f + al + atoms[rng.Intn(len(atoms))] + "("
			for i := 0; i < n; i++ {
				if i > 0 {
					p += "|"
				}
				m := rng.Intn(3)
				for j := 0; j < m; j++ {
					p += atoms[rng.Intn(len(atoms))]
				}
			}
			p += ")" + atoms[rng.Intn(len(atoms))] + ar
			return p
		case 2:
			return f + al + atoms[rng.Intn(len(atoms))] + ar
		default:
			return f + al + "(" + atoms[rng.Intn(len(atoms))] + "|" + atoms[rng.Intn(len(atoms))] + ")" + ar
		}
	}

	sampleChunks := []string{
		"", "a", "A", "k", "K", "s", "S", "0", "_", "-", ".", "\n", "\r", "\x00",
		"总", "耗", "😀", "\u212A", "\u017F", "\ufffd", "\xff", "\xfe", "\x80",
		"\xc0\xaf", "\xe2\x84", "\xed\xa0\x80", "ab_12", "INFO",
	}
	genInput := func() string {
		n := rng.Intn(6)
		s := ""
		for i := 0; i < n; i++ {
			s += sampleChunks[rng.Intn(len(sampleChunks))]
		}
		return s
	}

	repls := []string{"", "_", "XX", "中", "$$"}
	fastHits := 0
	totalPatterns := 0
	for i := 0; i < 4000; i++ {
		pat := genPattern()
		re, err := regexp.Compile(pat)
		if err != nil {
			continue
		}
		totalPatterns++
		m := NewMatcher(pat, re)
		if m.kind != matchRegexp {
			fastHits++
		}
		repl := repls[rng.Intn(len(repls))]
		r := NewReplacer(re, repl)

		for j := 0; j < 20; j++ {
			s := genInput()
			if got, want := m.MatchString(s), re.MatchString(s); got != want {
				t.Fatalf("DIFF Matcher: pat=%q kind=%d input=%q (validUTF8=%v): got=%v want=%v",
					pat, m.kind, s, utf8.ValidString(s), got, want)
			}
			wantR := re.ReplaceAllString(s, repl)
			gotR, ok := r.ReplaceAllString(s, DefaultMaxReplaceOutputBytes)
			if !ok || gotR != wantR {
				t.Fatalf("DIFF Replacer: pat=%q repl=%q fast=%d input=%q (validUTF8=%v): got=(%q,%v) want=%q",
					pat, repl, r.fast.kind, s, utf8.ValidString(s), gotR, ok, wantR)
			}
			gotExact, okExact := r.ReplaceAllString(s, len(wantR))
			if !okExact || gotExact != wantR {
				t.Fatalf("DIFF Replacer exact bound: pat=%q repl=%q fast=%d input=%q max=%d got=(%q,%v) want=%q",
					pat, repl, r.fast.kind, s, len(wantR), gotExact, okExact, wantR)
			}
			if len(wantR) > 0 {
				if _, okTight := r.ReplaceAllString(s, len(wantR)-1); okTight {
					t.Fatalf("DIFF Replacer tight bound: pat=%q repl=%q fast=%d input=%q max=%d expected false",
						pat, repl, r.fast.kind, s, len(wantR)-1)
				}
			}
		}
	}
	t.Logf("verified %d random patterns (%d specialized) x 20 inputs = %d pairs, 0 diffs",
		totalPatterns, fastHits, totalPatterns*20)
}

func FuzzMatcherAndReplacerParity(f *testing.F) {
	f.Add(`^go-biz`, `_`, `go-biz-member`)
	f.Add(`(?i)^traceid$`, ``, `TraceID`)
	f.Add(`(?i)^skytid$`, `_`, "\u017F\u212Aytid")
	f.Add(`(?i)^p_(alpha|sky|key)_`, `_`, "p_\u017Fky_1")
	f.Add(`^[a-z_][a-z0-9_]*$`, `_`, `abc_123`)
	f.Add(`[^A-Za-z0-9_]`, `_`, "vip等级-123\xff")
	f.Add(`[0-9]`, `X`, "总耗时123")
	f.Add(`^TID:`, ``, `TID:1234`)
	f.Add("\ufffd", `X`, "\xff")
	f.Add(`\x{D800}`, `X`, "\uFFFD")
	f.Add(`(?m)^\x{D800}`, `X`, "x\n\uFFFD")
	f.Add(`(?m)^foo`, `bar`, "x\nfoo")
	f.Add(`(?im)^sky`, `bar`, "中\n\u017Fky")
	f.Add(`[*?]`, `_`, "abc?def")

	f.Fuzz(func(t *testing.T, pat, repl, input string) {
		if len(pat) > 128 || len(repl) > 64 || len(input) > 256 {
			return
		}
		re, err := regexp.Compile(pat)
		if err != nil {
			return
		}
		m := NewMatcher(pat, re)
		if got, want := m.MatchString(input), re.MatchString(input); got != want {
			t.Fatalf("Matcher mismatch: pat=%q kind=%d input=%q got=%v want=%v", pat, m.kind, input, got, want)
		}

		r := NewReplacer(re, repl)
		wantR, wantOK := BoundedReplaceAllString(re, input, repl, 4096)
		gotR, gotOK := r.ReplaceAllString(input, 4096)
		if gotOK != wantOK || (wantOK && gotR != wantR) {
			t.Fatalf("Replacer mismatch: pat=%q repl=%q fast=%d input=%q got=(%q,%v) want=(%q,%v)",
				pat, repl, r.fast.kind, input, gotR, gotOK, wantR, wantOK)
		}
	})
}

// TestEscapedSurrogateLiteralGuard verifies that escaped surrogate code points
// (\x{D800}..\x{DFFF}) never trigger byte-level literal fast paths (where
// string([]rune{0xD800}) would silently become U+FFFD and falsely match U+FFFD).
func TestEscapedSurrogateLiteralGuard(t *testing.T) {
	patterns := []string{
		`\x{D800}`,
		`\x{DFFF}`,
		`^\x{D800}`,
		`^\x{D800}$`,
		`(?m)^\x{D800}`,
		`^(a|\x{D800})$`,
		`^pre_(a|\x{D800})_`,
		`[\x{D800}]`,
	}
	inputs := []string{
		"",
		"\uFFFD",
		"x\n\uFFFD",
		"pre_\uFFFD_",
		"\xff",
		"x\n\xff",
		"a",
	}
	for _, pat := range patterns {
		re := regexp.MustCompile(pat)
		m := NewMatcher(pat, re)
		if m.kind != matchRegexp {
			t.Errorf("surrogate pattern %q must stay on matchRegexp, got kind=%d", pat, m.kind)
		}
		for _, s := range inputs {
			if got, want := m.MatchString(s), re.MatchString(s); got != want {
				t.Errorf("Matcher(%q) on %q: got %v, want %v", pat, s, got, want)
			}
			r := NewReplacer(re, "X")
			wantR := re.ReplaceAllString(s, "X")
			gotR, ok := r.ReplaceAllString(s, DefaultMaxReplaceOutputBytes)
			if !ok || gotR != wantR {
				t.Errorf("Replacer(%q) on %q: got (%q,%v), want %q", pat, s, gotR, ok, wantR)
			}
		}
	}
}

// TestSingleCharClassExhaustiveParity verifies both fast-path classification
// and 100% RE2 equivalence across all ASCII bytes, all 1,111,936 valid Unicode
// scalar values, all 256 1-byte strings, and all 65,536 2-byte strings.
func TestSingleCharClassExhaustiveParity(t *testing.T) {
	cases := []struct {
		pat      string
		wantKind matchKind
	}{
		{`[*?]`, matchClassASCII},
		{`[0-9]`, matchClassASCII},
		{`[a-z]`, matchClassASCII},
		{`\s`, matchClassASCII},
		{`\d`, matchClassASCII},
		{`\w`, matchClassASCII},
		{`(?i)[a-f]`, matchClassASCII},
		{`[^a-z]`, matchClassIncludingHigh},
		{`[^A-Za-z0-9_]`, matchClassIncludingHigh},
		{`[^\x00-\x7f]`, matchClassIncludingHigh},
		{`\S`, matchClassIncludingHigh},
		{`\D`, matchClassIncludingHigh},
		{`\W`, matchClassIncludingHigh},
		// Mixed non-ASCII classes must stay on matchRegexp.
		{`(?i)[a-z]`, matchRegexp},
		{`(?i)[^a-z]`, matchRegexp},
		{`(?i)\w`, matchRegexp},
		{`\p{Han}`, matchRegexp},
		{`[^\x{FFFD}]`, matchRegexp},
	}

	// Verify exact kind and exhaustive scalar rune parity for every case.
	for _, tc := range cases {
		re := regexp.MustCompile(tc.pat)
		m := NewMatcher(tc.pat, re)
		if m.kind != tc.wantKind {
			t.Errorf("NewMatcher(%q).kind = %d, want %d", tc.pat, m.kind, tc.wantKind)
		}
		if got, want := m.MatchString(""), re.MatchString(""); got != want {
			t.Errorf("empty string mismatch for %q: got %v, want %v", tc.pat, got, want)
		}
		// Check all 256 single-byte strings (valid ASCII + invalid high bytes).
		var b1 [1]byte
		for b := 0; b < 256; b++ {
			b1[0] = byte(b)
			s := string(b1[:])
			if got, want := m.MatchString(s), re.MatchString(s); got != want {
				t.Fatalf("1-byte %02x mismatch for %q (kind=%d): got %v, want %v", b, tc.pat, m.kind, got, want)
			}
		}
		// Check all 1,111,936 valid Unicode scalar values.
		if tc.wantKind == matchClassASCII || tc.wantKind == matchClassIncludingHigh {
			var buf [utf8.UTFMax]byte
			for r := rune(0); r <= unicode.MaxRune; r++ {
				if !utf8.ValidRune(r) {
					continue
				}
				n := utf8.EncodeRune(buf[:], r)
				s := string(buf[:n])
				want := (r < utf8.RuneSelf && m.classMask.has(byte(r))) || (r >= utf8.RuneSelf && tc.wantKind == matchClassIncludingHigh)
				if got := m.MatchString(s); got != want {
					t.Fatalf("rune U+%04X mismatch for %q: got %v, want %v", r, tc.pat, got, want)
				}
			}
		}
	}

	// Exhaustive 65,536 two-byte string parity against stdlib regexp on representative classes.
	for _, pat := range []string{`[*?]`, `[^a-z]`, `[^\x00-\x7f]`} {
		re := regexp.MustCompile(pat)
		m := NewMatcher(pat, re)
		var buf [2]byte
		for hi := 0; hi < 256; hi++ {
			buf[0] = byte(hi)
			for lo := 0; lo < 256; lo++ {
				buf[1] = byte(lo)
				s := string(buf[:])
				if got, want := m.MatchString(s), re.MatchString(s); got != want {
					t.Fatalf("2-byte %02x%02x mismatch for %q: got %v, want %v", hi, lo, pat, got, want)
				}
			}
		}
	}
}

// TestMultilineBeginLineParityAndLinearScaling verifies RE2 equivalence for
// (?m)^lit and (?im)^lit, strict rejection of end-anchored/bare/embedded-LF
// variants, and linear (non-quadratic) behavior on repeated non-ASCII lines.
func TestMultilineBeginLineParityAndLinearScaling(t *testing.T) {
	cases := []struct {
		pat      string
		wantKind matchKind
	}{
		{`(?m)^foo`, matchLinePrefix},
		{`(?m)^fatal error: `, matchLinePrefix},
		{`(?m)^panic: `, matchLinePrefix},
		{`(?m)^a\nb`, matchLinePrefix},
		{`(?m)^\nfoo`, matchLinePrefix},
		{`(?m)^foo\r`, matchLinePrefix},
		{`(?m)^\$`, matchLinePrefix},
		{`(?im)^foo`, matchLinePrefixFoldASCII},
		{`(?im)^sky`, matchLinePrefixFoldASCII},
		{`(?im)^key`, matchLinePrefixFoldASCII},
		// Must stay on matchRegexp:
		{`(?m)^`, matchRegexp},
		{`(?m)^foo$`, matchRegexp},
		{`(?m)^foo\z`, matchRegexp},
		{`(?m)foo$`, matchRegexp},
		{`(?m)^$`, matchRegexp},
		{`(?im)^a\nb`, matchRegexp},
		{`(?im)^foo(?-i:Bar)`, matchRegexp},
		{`(?m)^\x{FFFD}`, matchRegexp},
		{`(?m)^\x{D800}`, matchRegexp},
		{`(?m)^\x{DFFF}`, matchRegexp},
	}

	inputs := []string{
		"",
		"\n",
		"a",
		"foo",
		"FOO",
		"fooX",
		"foo\r",
		"foo\r\n",
		"x\nfoo",
		"x\r\nfoo",
		"x\rfoo",
		"x\u2028foo",
		"\xff\nfoo\xfe",
		"x\n\xfffoo",
		"x\na\nb",
		"x\n\nfoo",
		"x\n$",
		"中\nFOO",
		"中\n\u017Fky",
		"中\n\u212Aey",
		"x\n\uFFFD",
		"x\n\xff",
		"fatal error: runtime\npanic: boom",
		"2026-12-28 ERROR\npanic: nil pointer",
	}

	for _, tc := range cases {
		re := regexp.MustCompile(tc.pat)
		m := NewMatcher(tc.pat, re)
		if m.kind != tc.wantKind {
			t.Errorf("NewMatcher(%q).kind = %d, want %d", tc.pat, m.kind, tc.wantKind)
		}
		for _, s := range inputs {
			if got, want := m.MatchString(s), re.MatchString(s); got != want {
				t.Errorf("Matcher(%q, kind=%d) on %q: got %v, want %v", tc.pat, m.kind, s, got, want)
			}
		}
	}

	// Non-quadratic sanity check: (?im)^sky on 4000 non-ASCII lines must complete
	// in linear time via single regexp fallback (not O(n^2)).
	reSky := regexp.MustCompile(`(?im)^sky`)
	mSky := NewMatcher(`(?im)^sky`, reSky)
	bigMiss := strings.Repeat("中\n", 4000)
	if mSky.MatchString(bigMiss) {
		t.Fatal("expected false on repeated CJK lines")
	}
	bigHit := bigMiss + "\u017Fky"
	if !mSky.MatchString(bigHit) {
		t.Fatal("expected true when final line has U+017F fold match")
	}
}
