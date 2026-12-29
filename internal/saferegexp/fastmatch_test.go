// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package saferegexp

import (
	"regexp"
	"strings"
	"testing"
)

func TestMatcherParityWithStdlibRegexp(t *testing.T) {
	patterns := []string{
		// Exact / prefix / suffix / contains literals
		`foo`,
		`^go-biz`,
		`^__truncated`,
		`^content_`,
		`^content_message_`,
		`service$`,
		`^exact_literal$`,
		`[.]`,
		`-`,

		// Case-insensitive ASCII literals (including k/s Unicode fold chars)
		`(?i)^traceid$`,
		`(?i)^logdate$`,
		`(?i)^message$`,
		`(?i)^iris$`,
		`(?i)^skytid$`,
		`(?i)^key$`,
		`(?i)^content_`,
		`(?i)^sky_`,
		`(?i)panic日志`,

		// Multiline (?m) must NOT use BeginText/EndText fast path
		`(?m)^foo`,
		`(?m)bar$`,
		`(?m)^foo$`,

		// Anchored alternations (case-sensitive & case-insensitive)
		`^(INFO|info|Info)$`,
		`^(INFO|info|\[INFO\])$`,
		`^(WARN|warn|WARNING|warning|\[WARN\]|\[WARNING\])$`,
		`^(paycenter|smartdesk)-`,
		`^(message|content_message)_`,
		`(?i)^content_message_iris_(respbodydecrypt|plaintext|reqbody)_`,
		`(?i)^content_k_(foo|bar)_`,
		`(?i)^prefix_(alpha|beta|gamma)$`,
		`^(|empty_alt)$`,

		// Anchored strictly-ASCII char-class sequences
		`^[a-z_][a-z0-9_]*$`,
		`^[A-Za-z_][A-Za-z0-9_]*$`,
		`^_+$`,
		`^[A-Za-z0-9_]+$`,
		`^[0-9]{10}[.][0-9]{3}$`,
		`^1[0-9]{18}$`,
		`(?i)^[a-f0-9]+$`,
		`(?i)^[a-z_]+$`,
		`^[a-z]{0,4}$`,
		`^$`,

		// General complex regexes (fallback to stdlib regexp)
		`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}([.][0-9]{1,9})?([+-][0-9]{2}:[0-9]{2}|Z)$`,
		`_(iris_reqheader|iris_respheader|grpc_header|iris_header)_`,
		`(?i)^\[?panic\]?$`,
		`[*?]`,
		`[^A-Za-z0-9_]`,
	}

	inputs := []string{
		"",
		"a",
		"_",
		"___",
		"foo",
		"foobar",
		"x\nfoo",
		"bar\nx",
		"go-biz-member-center-v2",
		"x-go-biz",
		"__truncated_body",
		"content_message_iris_reqHeader",
		"content_message_iris_reqBody_leak",
		"CONTENT_MESSAGE_IRIS_PLAINTEXT_foo",
		"content_k_foo_x",
		"content_\u212A_foo_x", // Unicode Kelvin sign U+212A folds to 'k'
		"content_\u212A_bar_x",
		"key",
		"KEY",
		"\u212Aey",  // Kelvin + "ey"
		"iri\u017F", // "iri" + long-s U+017F folds to 's'
		"IRIS",
		"\u017Fkytid", // long-s + "kytid"
		"s\u212Aytid", // 's' + Kelvin + "ytid"
		"sky_abc",
		"\u017F\u212Ay_abc", // long-s + Kelvin + "y_abc"
		"traceId",
		"TRACEID",
		"traceId\n",
		"logDate",
		"Message",
		"INFO",
		"info",
		"[INFO]",
		"Info",
		"WARN",
		"[WARNING]",
		"paycenter-api",
		"smartdesk-worker",
		"paycenter",
		"message_content",
		"content_message_url",
		"User-Agent",
		"x_request_id",
		"1792582819.099",
		"1792582819.09",
		"1792582819099000000",
		"2792582819099000000",
		"deadBEEF09",
		"deadbeef\u017F",
		"abc_def",
		"abc_\u212A",
		"总耗时 12ms",
		"panic日志 happened",
		"PANIC日志",
		"abc\xffdef", // invalid UTF-8
		"\xff\xfe",
		"service",
		"my-service",
		"exact_literal",
		"prefix_ALPHA",
		"prefix_Beta",
		"2026-11-24T11:08:35.931+08:00",
		"a*b",
		"a?b",
		"plain",
		"a_b\n",
	}

	for _, pat := range patterns {
		re := regexp.MustCompile(pat)
		m := NewMatcher(pat, re)
		for _, s := range inputs {
			want := re.MatchString(s)
			got := m.MatchString(s)
			if got != want {
				t.Errorf("pattern=%q kind=%d input=%q: got %v, want %v", pat, m.kind, s, got, want)
			}
		}
	}

	// Verify key patterns actually engage specialized fast paths (not matchRegexp).
	expectedFast := []string{
		`^go-biz`,
		`(?i)^traceid$`,
		`^(INFO|info|\[INFO\])$`,
		`^(paycenter|smartdesk)-`,
		`(?i)^content_message_iris_(respbodydecrypt|plaintext|reqbody)_`,
		`^[a-z_][a-z0-9_]*$`,
		`^[A-Za-z_][A-Za-z0-9_]*$`,
		`^_+$`,
		`^[0-9]{10}[.][0-9]{3}$`,
		`^1[0-9]{18}$`,
		`[*?]`,
		`[^a-z]`,
		`(?m)^foo`,
		`(?im)^panic: `,
	}
	for _, pat := range expectedFast {
		re := regexp.MustCompile(pat)
		m := NewMatcher(pat, re)
		if m.kind == matchRegexp {
			t.Errorf("expected pattern %q to use fast matcher, fell back to matchRegexp", pat)
		}
	}

	// Verify unsupported (?m) patterns stay on matchRegexp.
	for _, pat := range []string{`(?m)^`, `(?m)bar$`, `(?m)^foo$`, `(?m)^foo\z`, `(?im)^a\nb`} {
		re := regexp.MustCompile(pat)
		m := NewMatcher(pat, re)
		if m.kind != matchRegexp {
			t.Errorf("expected multiline pattern %q to stay on matchRegexp, got kind=%d", pat, m.kind)
		}
	}
}

func TestReplacerFastPathParityAndBounds(t *testing.T) {
	cases := []struct {
		pat  string
		repl string
		fast replaceFastKind
	}{
		{`[^A-Za-z0-9_]`, `_`, replaceFastASCIIClass},
		{`[^A-Za-z0-9_]`, ``, replaceFastASCIIClass},
		{`[^A-Za-z0-9_]`, `__`, replaceFastASCIIClass},
		{`[0-9]`, `X`, replaceFastASCIIClass},
		{`[^\x00-\x7f]`, `?`, replaceFastASCIIClass},
		{`\p{Han}`, `*`, replaceFastASCIIClass},
		{`[.]`, ``, replaceFastLiteral},
		{`-`, `_`, replaceFastLiteral},
		{`/`, `-`, replaceFastLiteral},
		{`^TID:`, ``, replaceFastPrefixLiteral},
		{`^content_message_`, `content_`, replaceFastPrefixLiteral},
		{`(?m)^TID:`, ``, replaceFastNone},
		{`(?i)^TID:`, ``, replaceFastNone},
		{`(?i)abc`, `x`, replaceFastNone},
	}

	inputs := []string{
		"",
		"clean_key_123",
		"User-Agent",
		"CloudFront-Viewer-JA3-Fingerprint",
		"1792582819.099",
		"2026/11/24 11:22:40",
		"TID:1234567890abcdef",
		"notTID:123",
		"TID:123\nTID:456",
		"content_message_iris_url",
		"a-b.c/d!@#",
		"总耗时_12ms",        // multi-byte UTF-8: each CJK rune becomes ONE '_'
		"key\xff\xfe-val", // invalid UTF-8 bytes
		"a\nb\tc",         // control whitespace
		strings.Repeat("a-", 32),
	}

	for _, tc := range cases {
		re := regexp.MustCompile(tc.pat)
		r := NewReplacer(re, tc.repl)
		if r.fast.kind != tc.fast {
			t.Errorf("pattern=%q repl=%q: fast.kind=%d, want %d", tc.pat, tc.repl, r.fast.kind, tc.fast)
		}
		for _, s := range inputs {
			want := re.ReplaceAllLiteralString(s, tc.repl)
			got, ok := r.ReplaceAllString(s, DefaultMaxReplaceOutputBytes)
			if !ok || got != want {
				t.Errorf("pattern=%q repl=%q input=%q: got (%q, %v), want (%q, true)", tc.pat, tc.repl, s, got, ok, want)
			}

			// Boundary check: exact maxBytes == len(want) must succeed, len(want)-1 must fail.
			gotExact, okExact := r.ReplaceAllString(s, len(want))
			if !okExact || gotExact != want {
				t.Errorf("exact bound pattern=%q repl=%q input=%q max=%d: got (%q, %v), want (%q, true)",
					tc.pat, tc.repl, s, len(want), gotExact, okExact, want)
			}
			if len(want) > 0 {
				_, okTight := r.ReplaceAllString(s, len(want)-1)
				if okTight {
					t.Errorf("tight bound pattern=%q repl=%q input=%q max=%d: expected false, got true",
						tc.pat, tc.repl, s, len(want)-1)
				}
			}
		}
	}

	// Verify CJK/UTF-8 strings stay on the fast path (zero fallback) for uniform
	// non-ASCII classes ([^A-Za-z0-9_], [0-9]) and only fall back for mixed Unicode classes (\p{Han}).
	reNeg := regexp.MustCompile(`[^A-Za-z0-9_]`)
	rNeg := NewReplacer(reNeg, "_")
	outNeg, okNeg, handledNeg := replaceASCIIClass("vip等级-123总耗时", rNeg.fast.asciiMask, rNeg.fast.nonASCII, "_", DefaultMaxReplaceOutputBytes)
	if !handledNeg || !okNeg || outNeg != "vip___123___" {
		t.Fatalf("negated ASCII class on CJK: out=%q ok=%v handled=%v", outNeg, okNeg, handledNeg)
	}
	rePos := regexp.MustCompile(`[0-9]`)
	rPos := NewReplacer(rePos, "X")
	outPos, okPos, handledPos := replaceASCIIClass("总耗时123毫秒", rPos.fast.asciiMask, rPos.fast.nonASCII, "X", DefaultMaxReplaceOutputBytes)
	if !handledPos || !okPos || outPos != "总耗时XXX毫秒" {
		t.Fatalf("positive ASCII class on CJK: out=%q ok=%v handled=%v", outPos, okPos, handledPos)
	}
	outNoMatch, okNoMatch, handledNoMatch := replaceASCIIClass("纯中文日志无数字", rPos.fast.asciiMask, rPos.fast.nonASCII, "X", DefaultMaxReplaceOutputBytes)
	if !handledNoMatch || !okNoMatch || outNoMatch != "纯中文日志无数字" {
		t.Fatalf("positive ASCII class no-match on CJK: out=%q ok=%v handled=%v", outNoMatch, okNoMatch, handledNoMatch)
	}
	reHan := regexp.MustCompile(`\p{Han}`)
	rHan := NewReplacer(reHan, "*")
	_, _, handledHan := replaceASCIIClass("abc中文", rHan.fast.asciiMask, rHan.fast.nonASCII, "*", DefaultMaxReplaceOutputBytes)
	if handledHan {
		t.Fatalf("expected mixed Unicode class \\p{Han} to fall back on CJK input")
	}
}
