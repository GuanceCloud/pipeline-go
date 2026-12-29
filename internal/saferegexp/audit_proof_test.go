// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package saferegexp

import (
	"math/rand"
	"regexp"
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
		"\x80",           // lone continuation byte
		"\xbf",           // lone continuation byte
		"\xc0\xaf",       // overlong '/'
		"\xc0\x80",       // overlong NUL
		"\xe2\x84",       // truncated U+212A
		"\xed\xa0\x80",   // UTF-16 surrogate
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
		"a", "k", "s", "K", "S", "0", "_", "-", ".", "总", "耗时", "😀", "\ufffd",
		"[a-z]", "[a-z_]", "[A-Za-z0-9_]", "[^A-Za-z0-9_]", "[0-9]", "[^0-9]",
		"[\x00-\x7f]", "[^\x00-\x7f]", "[\x80-\xff]", "[a-f0-9]", `[^\u4e00]`,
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
	f.Add(`(?m)^foo`, `bar`, "x\nfoo")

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
