// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package grokpatterns

import (
	"fmt"
	"math/rand"
	"regexp"
	"regexp/syntax"
	"sort"
	"strings"
	"testing"

	"github.com/GuanceCloud/grok"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Exact original origin/main pattern strings before NFA slimming, kept in
// tests solely as the ground-truth differential oracle.
const (
	origIPV6Pattern         = `(?:(?:(?:[0-9A-Fa-f]{1,4}:){7}(?:[0-9A-Fa-f]{1,4}|:))|(?:(?:[0-9A-Fa-f]{1,4}:){6}(?::[0-9A-Fa-f]{1,4}|(?:(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(?:\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)){3})|:))|(?:(?:[0-9A-Fa-f]{1,4}:){5}(?:(?:(?::[0-9A-Fa-f]{1,4}){1,2})|:(?:(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(?:\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)){3})|:))|(?:(?:[0-9A-Fa-f]{1,4}:){4}(?:(?:(?::[0-9A-Fa-f]{1,4}){1,3})|(?:(?::[0-9A-Fa-f]{1,4})?:(?:(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(?:\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)){3}))|:))|(?:(?:[0-9A-Fa-f]{1,4}:){3}(?:(?:(?::[0-9A-Fa-f]{1,4}){1,4})|(?:(?::[0-9A-Fa-f]{1,4}){0,2}:(?:(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(?:\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)){3}))|:))|(?:(?:[0-9A-Fa-f]{1,4}:){2}(?:(?:(?::[0-9A-Fa-f]{1,4}){1,5})|(?:(?::[0-9A-Fa-f]{1,4}){0,3}:(?:(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(?:\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)){3}))|:))|(?:(?:[0-9A-Fa-f]{1,4}:){1}(?:(?:(?::[0-9A-Fa-f]{1,4}){1,6})|(?:(?::[0-9A-Fa-f]{1,4}){0,4}:(?:(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(?:\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)){3}))|:))|(?::(?:(?:(?::[0-9A-Fa-f]{1,4}){1,7})|(?:(?::[0-9A-Fa-f]{1,4}){0,5}:(?:(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(?:\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)){3}))|:)))(?:%.+)?`
	origIPPattern           = `(?:%{IPV6}|%{IPV4})`
	origMonthPattern        = `\b(?:Jan(?:uary|uar)?|Feb(?:ruary|ruar)?|M(?:a|ä)?r(?:ch|z)?|Apr(?:il)?|Ma(?:y|i)?|Jun(?:e|i)?|Jul(?:y)?|Aug(?:ust)?|Sep(?:tember)?|O(?:c|k)?t(?:ober)?|Nov(?:ember)?|De(?:c|z)(?:ember)?)\b`
	origYearPattern         = `(\d\d){1,2}`
	origHTTPD24ErrLog       = `\[%{HTTPDERROR_DATE:timestamp}\] \[%{WORD:module}:%{LOGLEVEL:loglevel}\] \[pid %{POSINT:pid}:tid %{NUMBER:tid}\]( \(%{POSINT:proxy_errorcode}\)%{DATA:proxy_errormessage}:)?( \[client %{IPORHOST:client}:%{POSINT:clientport}\])? %{DATA:errorcode}: %{GREEDYDATA:message}`
	origMainMonthPattern    = `\b(?:Jan(?:uary?)?|Feb(?:ruary?)?|M[aä]?r(?:ch|z)?|Apr(?:il)?|Ma[yi]?|Jun[ei]?|Jul(?:y)?|Aug(?:ust)?|Sep(?:tember)?|O[ck]?t(?:ober)?|Nov(?:ember)?|De[cz](?:ember)?)\b`
	origMainMonthDayPattern = `(?:(?:0[1-9])|(?:[12][0-9])|(?:3[01])|[1-9])`
	origMainDayPattern      = `(?:Mon(?:day)?|Tue(?:sday)?|Wed(?:nesday)?|Thu(?:rsday)?|Fri(?:day)?|Sat(?:urday)?|Sun(?:day)?)`
	origMainMACPattern      = `(?:%{CISCOMAC}|%{WINDOWSMAC}|%{COMMONMAC})`
	origMainHostnamePattern = `\b(?:[0-9A-Za-z][0-9A-Za-z-]{0,62})(?:\.(?:[0-9A-Za-z][0-9A-Za-z-]{0,62}))*(?:\.?|\b)`
	origMainURIPathPattern  = `(?:/[A-Za-z0-9$.+!*'(){},~:;=@#%_\-]*)+`
	origMainISO8601Sec      = `(?:%{SECOND}|60)`
)

func originalPatternMap() map[string]string {
	m := CopyDefaultPatterns()
	m["IPV6"] = origIPV6Pattern
	m["IP"] = origIPPattern
	m["MONTH"] = origMonthPattern
	m["YEAR"] = origYearPattern
	m["HTTPD24_ERRORLOG"] = origHTTPD24ErrLog
	m["MONTHDAY"] = origMainMonthDayPattern
	m["DAY"] = origMainDayPattern
	m["MAC"] = origMainMACPattern
	m["HOSTNAME"] = origMainHostnamePattern
	m["URIPATH"] = origMainURIPathPattern
	m["ISO8601_SECOND"] = origMainISO8601Sec
	return m
}

func originMainPatternMap() map[string]string {
	m := CopyDefaultPatterns()
	m["MONTH"] = origMainMonthPattern
	m["MONTHDAY"] = origMainMonthDayPattern
	m["DAY"] = origMainDayPattern
	m["MAC"] = origMainMACPattern
	m["HOSTNAME"] = origMainHostnamePattern
	m["URIPATH"] = origMainURIPathPattern
	m["ISO8601_SECOND"] = origMainISO8601Sec
	return m
}

func nfaNumInst(t testing.TB, expr string) int {
	t.Helper()
	re, err := syntax.Parse(expr, syntax.Perl)
	require.NoError(t, err)
	prog, err := syntax.Compile(re.Simplify())
	require.NoError(t, err)
	return len(prog.Inst)
}

func assertRegexpExactEquivalence(t *testing.T, label string, origRe, slimRe *regexp.Regexp, corpus []string) {
	t.Helper()
	for _, s := range corpus {
		gotSub := slimRe.FindStringSubmatchIndex(s)
		wantSub := origRe.FindStringSubmatchIndex(s)
		if !intSlicesEqual(wantSub, gotSub) {
			t.Fatalf("[%s] FindStringSubmatchIndex mismatch on %q: want=%v got=%v", label, s, wantSub, gotSub)
		}
		gotAll := slimRe.FindAllStringIndex(s, -1)
		wantAll := origRe.FindAllStringIndex(s, -1)
		if !intMatrixEqual(wantAll, gotAll) {
			t.Fatalf("[%s] FindAllStringIndex mismatch on %q: want=%v got=%v", label, s, wantAll, gotAll)
		}
	}
}

func intSlicesEqual(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func intMatrixEqual(a, b [][]int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !intSlicesEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

func buildIPV6DifferentialCorpus() []string {
	hexTokens := []string{"0", "1", "a", "FF", "db8", "2001", "abcd", "FFFF", "0000", "192", "255", "256", "999", "12345"}
	v4Tokens := []string{"0.0.0.0", "127.0.0.1", "192.0.2.128", "255.255.255.255", "256.0.0.1", "192.168.01.1", "1.2.3", "1.2.3.4.5", "10.0.0.1"}

	inputs := []string{
		// Empty, degenerate, leading/trailing colons, double ::
		"", ":", "::", ":::", "::::", "1:", ":1", "1::", "::1", "::1::", "1::2::3", "1:2::3::4",
		// Standard IPv6 & boundary hex lengths
		"2001:0db8:85a3:0000:0000:8a2e:0370:7334",
		"2001:db8:85a3::8a2e:370:7334",
		"0000:0000:0000:0000:0000:0000:0000:0001",
		"ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff",
		"FFFF:0000:aBcD:1:23:456:7890:0",
		"1:2:3:4:5:6:7:8",
		"1:2:3:4:5:6:7:8:9",
		"1:2:3:4:5:6:7::",
		"1:2:3:4:5:6:7::1",
		"1:2:3:4:5:6::1",
		"1:2:3:4:5:6::1:2",
		"1:2:3:4:5:6::192.0.2.128",
		"12345::1", "1::12345", "12345:2:3:4:5:6:7:8", "1:2:3:4:5:6:7:12345",
		// IPv4-mapped & IPv4-embedded in every compression position
		"::192.0.2.128",
		"::ffff:192.0.2.128",
		"::ffff:0:192.0.2.128",
		"0:0:0:0:0:ffff:192.0.2.1",
		"0:0:0:0:0:0:192.0.2.1",
		"0:0:0:0:0:0:0:192.0.2.1",
		"1::192.168.1.1",
		"1:2::192.168.1.1",
		"1:2:3::192.168.1.1",
		"1:2:3:4::192.168.1.1",
		"1:2:3:4:5::192.168.1.1",
		"1:2:3:4:5::0.0.0.0",
		"1:2:3:4:5:6:192.0.2.1",
		"1:2:3:4:5:6:7:192.0.2.1",
		"::1:2:192.168.1.1",
		"::1:2:3:4:5:192.168.1.1",
		"::1:2:3:4:5:6:192.168.1.1",
		"::ffff:256.0.2.128",
		"::ffff:192.168.001.1",
		"::ffff:01.02.03.04",
		// Zone IDs
		"fe80::1%eth0", "fe80::1%25eth0", "fe80::1%", "fe80::%eth0", "::%eth0", "::1%lo0",
		"fe80::1%eth0 trailing", "2001:db8::1%en0:8080",
		// Substring / surrounding text / greedy span traps
		"foo::1bar", "abc:def::ghi", "prefix1:2::3suffix",
		"192.168.1.1", "192.168.1.1:8080", "192.168.1.1::1", "1.2.3.4:5:6:7:8",
		"192.168.1.50 - frank [15/Jun/2026:13:55:36 -0700] \"GET /apache_pb.gif HTTP/1.0\" 200 2326",
		"2001:db8::1 - frank [15/Jun/2026:13:55:36 -0700] \"GET /apache_pb.gif HTTP/1.0\" 200 2326",
		"::ffff:192.0.2.128 - frank [15/Jun/2026:13:55:36 -0700] \"GET /apache_pb.gif HTTP/1.0\" 200 2326",
		"web-01.example.com - frank [15/Jun/2026:13:55:36 -0700] \"GET /apache_pb.gif HTTP/1.0\" 200 2326",
		"192.168.1.50 - frank [15/Jun/2026:13:55:36 -0700] \"GET /api/v1/orders HTTP/1.1\" 200 2326 \"https://example.com\" \"curl/8.6\"",
		"2001:db8::1 - frank [15/Jun/2026:13:55:36 -0700] \"GET /api/v1/orders HTTP/1.1\" 200 2326 \"https://example.com\" \"curl/8.6\"",
		"http://[::1]:8080/path?x=1", "http://2001:db8::1:8080/path", "http://192.168.1.1:8080/path",
		"[Mon Jun 15 13:55:36 2026] [error] [client 2001:db8::1] File does not exist",
		"[Mon Jun 15 13:55:36 2026] [core:error] [pid 1234:tid 5678] [client ::ffff:192.0.2.128:54321] AH00126: failed",
	}

	// Exhaustive (k, j) matrix for 0 <= k <= 8 and 0 <= j <= 8.
	for k := 0; k <= 8; k++ {
		leftParts := make([]string, k)
		for i := 0; i < k; i++ {
			leftParts[i] = fmt.Sprintf("%x", i+1)
		}
		left := strings.Join(leftParts, ":")
		if k >= 1 {
			inputs = append(inputs, left, left+":", left+"::", left+"::%eth0")
			for _, v4 := range v4Tokens[:5] {
				inputs = append(inputs, left+":"+v4, left+"::"+v4)
			}
		}
		for j := 0; j <= 8; j++ {
			rightParts := make([]string, j)
			for i := 0; i < j; i++ {
				rightParts[i] = fmt.Sprintf("%x", i+10)
			}
			right := strings.Join(rightParts, ":")
			s := left + "::" + right
			inputs = append(inputs, s, s+"%eth0", "foo "+s+" bar")
			if k+j <= 7 {
				var sv string
				if j == 0 {
					sv = left + "::192.0.2.128"
				} else {
					sv = left + "::" + right + ":192.0.2.128"
				}
				inputs = append(inputs, sv, sv+":80", "foo "+sv+" bar")
			}
		}
	}

	// Deterministic fuzz-style generated strings mixing hex, colons, IPv4, dots, zone IDs, noise.
	rng := rand.New(rand.NewSource(20261227))
	vocab := append([]string{":", "::", ".", "%", "%eth0", " ", "x", "g", "z"}, hexTokens...)
	vocab = append(vocab, v4Tokens...)
	for i := 0; i < 4000; i++ {
		n := 1 + rng.Intn(14)
		var sb strings.Builder
		for j := 0; j < n; j++ {
			sb.WriteString(vocab[rng.Intn(len(vocab))])
		}
		inputs = append(inputs, sb.String())
	}

	return inputs
}

func TestEmbeddedIPv4OctetExactEquivalence(t *testing.T) {
	origRe := regexp.MustCompile(`(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)`)
	slimRe := regexp.MustCompile(`(?:2(?:5[0-5]|[0-4]\d)|(?:1\d|[1-9])?\d)`)
	origAnch := regexp.MustCompile(`^(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)$`)
	slimAnch := regexp.MustCompile(`^(?:2(?:5[0-5]|[0-4]\d)|(?:1\d|[1-9])?\d)$`)

	corpus := make([]string, 0, 4000)
	for n := 0; n <= 999; n++ {
		corpus = append(corpus,
			fmt.Sprintf("%d", n),
			fmt.Sprintf("%02d", n),
			fmt.Sprintf("%03d", n),
			fmt.Sprintf("%d.1", n),
		)
	}
	assertRegexpExactEquivalence(t, "v4_octet_unanchored", origRe, slimRe, corpus)
	assertRegexpExactEquivalence(t, "v4_octet_anchored", origAnch, slimAnch, corpus)
}

func TestSlimmedPatternsDifferentialEquivalence(t *testing.T) {
	origDe, origErrs := grok.DenormalizePatternsFromMap(originalPatternMap())
	require.Empty(t, origErrs)
	slimDe, slimErrs := grok.DenormalizePatternsFromMap(CopyDefaultPatterns())
	require.Empty(t, slimErrs)

	corpus := buildIPV6DifferentialCorpus()

	// Verify standalone, anchored, tricky continuation contexts, and all composite patterns.
	checks := []struct {
		name string
		orig string
		slim string
	}{
		{"IPV6_unanchored", origDe["IPV6"].Denormalized(), slimDe["IPV6"].Denormalized()},
		{"IPV6_anchored", `^(?:` + origDe["IPV6"].Denormalized() + `)$`, `^(?:` + slimDe["IPV6"].Denormalized() + `)$`},
		{"IPV6_ctx_space", `(?:` + origDe["IPV6"].Denormalized() + `) `, `(?:` + slimDe["IPV6"].Denormalized() + `) `},
		{"IPV6_ctx_v4_or_end",
			`(?P<ip>` + origDe["IPV6"].Denormalized() + `)(?P<tail>192\.168\.1\.1|:2:192\.168\.1\.1|$)`,
			`(?P<ip>` + slimDe["IPV6"].Denormalized() + `)(?P<tail>192\.168\.1\.1|:2:192\.168\.1\.1|$)`},
		{"IPV6_ctx_colon_port",
			`(?P<ip>` + origDe["IPV6"].Denormalized() + `):(?P<port>[0-9]+)`,
			`(?P<ip>` + slimDe["IPV6"].Denormalized() + `):(?P<port>[0-9]+)`},
		{"IP_unanchored", origDe["IP"].Denormalized(), slimDe["IP"].Denormalized()},
		{"IP_anchored", `^(?:` + origDe["IP"].Denormalized() + `)$`, `^(?:` + slimDe["IP"].Denormalized() + `)$`},
		{"IPORHOST", origDe["IPORHOST"].Denormalized(), slimDe["IPORHOST"].Denormalized()},
		{"HOSTPORT", origDe["HOSTPORT"].Denormalized(), slimDe["HOSTPORT"].Denormalized()},
		{"URI", origDe["URI"].Denormalized(), slimDe["URI"].Denormalized()},
		{"COMMONAPACHELOG", origDe["COMMONAPACHELOG"].Denormalized(), slimDe["COMMONAPACHELOG"].Denormalized()},
		{"COMBINEDAPACHELOG", origDe["COMBINEDAPACHELOG"].Denormalized(), slimDe["COMBINEDAPACHELOG"].Denormalized()},
		{"HTTPD_ERRORLOG", origDe["HTTPD_ERRORLOG"].Denormalized(), slimDe["HTTPD_ERRORLOG"].Denormalized()},
	}

	for _, ck := range checks {
		t.Run(ck.name, func(t *testing.T) {
			assertRegexpExactEquivalence(t, ck.name,
				regexp.MustCompile(ck.orig),
				regexp.MustCompile(ck.slim),
				corpus)
		})
	}
}

func TestMonthDifferentialEquivalence(t *testing.T) {
	origRe := regexp.MustCompile(origMonthPattern)
	slimRe := regexp.MustCompile(defaultPatterns["MONTH"])

	corpus := []string{
		"Jan", "Januar", "January", "Januarys", "Janu", "Ja",
		"Feb", "Februar", "February", "Febru", "Fe",
		"Mar", "March", "Mär", "März", "Mr", "Mrz", "Mrch", "Märch", "Marz",
		"Apr", "April", "Apri",
		"Ma", "May", "Mai", "Mays",
		"Jun", "June", "Juni",
		"Jul", "July", "Juli",
		"Aug", "August",
		"Sep", "September", "Sept",
		"Oct", "October", "Okt", "Oktober", "Ot", "Otober",
		"Nov", "November",
		"Dec", "December", "Dez", "Dezember", "De",
		"15/Jun/2026:13:55:36", "01/Januar/2026", "02/Februar/2026", "03/März/2026",
		"prefix Jan Feb Mar suffix", "notamonth January123",
	}
	assertRegexpExactEquivalence(t, "MONTH", origRe, slimRe, corpus)
}

func TestDefaultPatternsNFASlimmingAndRuntimeSync(t *testing.T) {
	origDe, origErrs := grok.DenormalizePatternsFromMap(originalPatternMap())
	require.Empty(t, origErrs)
	slimDe, slimErrs := grok.DenormalizePatternsFromMap(CopyDefaultPatterns())
	require.Empty(t, slimErrs)

	// Verify runtime.DenormalizedGlobalPatterns is synced at init time.
	for name, slimGP := range slimDe {
		rtGP, ok := runtime.DenormalizedGlobalPatterns[name]
		require.True(t, ok, "missing %s in runtime.DenormalizedGlobalPatterns", name)
		assert.Equal(t, slimGP.Denormalized(), rtGP.Denormalized(), "runtime mismatch for %s", name)
	}

	// Verify NFA NumInst reductions across key high-cost default patterns.
	checks := []struct {
		name     string
		maxAfter int
	}{
		{"IPV6", 630},               // baseline: 1067
		{"IP", 680},                 // baseline: 1119
		{"IPORHOST", 940},           // baseline: 1377
		{"HOSTPORT", 950},           // baseline: 1383
		{"URI", 980},                // baseline: 1413
		{"COMMONAPACHELOG", 1450},   // baseline: 1880
		{"COMBINEDAPACHELOG", 1490}, // baseline: 1924
		{"HTTPD_ERRORLOG", 2750},    // baseline: 3626
	}
	for _, ck := range checks {
		before := nfaNumInst(t, origDe[ck.name].Denormalized())
		after := nfaNumInst(t, slimDe[ck.name].Denormalized())
		assert.Less(t, after, before, "%s NFA NumInst must decrease (before=%d after=%d)", ck.name, before, after)
		assert.LessOrEqual(t, after, ck.maxAfter, "%s NFA NumInst=%d exceeds target %d", ck.name, after, ck.maxAfter)
	}
}

func BenchmarkDefaultPatternsBeforeAfter(b *testing.B) {
	origDe, origErrs := grok.DenormalizePatternsFromMap(originalPatternMap())
	if len(origErrs) > 0 {
		b.Fatal(origErrs)
	}
	slimDe, slimErrs := grok.DenormalizePatternsFromMap(CopyDefaultPatterns())
	if len(slimErrs) > 0 {
		b.Fatal(slimErrs)
	}

	cases := []struct {
		name    string
		pattern string
		input   string
	}{
		{"IPV6_Match", "IPV6", "2001:db8::1"},
		{"IPV6_Mismatch", "IPV6", "192.168.1.50"},
		{"IP_V4Match", "IP", "192.168.1.50"},
		{"IP_V6Match", "IP", "2001:db8::1"},
		{"IPORHOST_V4Match", "IPORHOST", "192.168.1.50"},
		{"IPORHOST_HostMatch", "IPORHOST", "web-01.example.com"},
		{"COMMONAPACHELOG_Match", "COMMONAPACHELOG", `192.168.1.50 - frank [15/Jun/2026:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.0" 200 2326`},
		{"COMMONAPACHELOG_Mismatch", "COMMONAPACHELOG", `not a valid apache log line at all 1234567890 abcdefghijklmnopqrstuvwxyz foo bar baz`},
		{"COMBINEDAPACHELOG_Match", "COMBINEDAPACHELOG", `192.168.1.50 - frank [15/Jun/2026:13:55:36 -0700] "GET /api/v1/orders?limit=50 HTTP/1.1" 200 2326 "https://example.com/shop" "Mozilla/5.0"`},
		{"COMBINEDAPACHELOG_Mismatch", "COMBINEDAPACHELOG", `not a valid combined apache log line 1234567890 abcdefghijklmnopqrstuvwxyz foo bar baz qux`},
	}

	for _, tc := range cases {
		origRe := regexp.MustCompile(origDe[tc.pattern].Denormalized())
		slimRe := regexp.MustCompile(slimDe[tc.pattern].Denormalized())
		b.Run(tc.name+"/Before", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = origRe.FindStringSubmatchIndex(tc.input)
			}
		})
		b.Run(tc.name+"/After", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = slimRe.FindStringSubmatchIndex(tc.input)
			}
		})
	}
}

// assertProductDFAEquivalent proves exact regular-language equivalence L(orig) == L(slim)
// over all finite strings by constructing the product DFA over equivalence-class
// representative runes derived from both compiled syntax.Progs.
func assertProductDFAEquivalent(t *testing.T, label, origExpr, slimExpr string) {
	t.Helper()
	compileProg := func(expr string) *syntax.Prog {
		re, err := syntax.Parse(expr, syntax.Perl)
		require.NoError(t, err, label)
		prog, err := syntax.Compile(re.Simplify())
		require.NoError(t, err, label)
		return prog
	}
	p1 := compileProg(origExpr)
	p2 := compileProg(slimExpr)

	// Partition Unicode rune space by collecting all boundary points referenced
	// in either NFA, yielding a small exact set of representative runes.
	boundaries := map[rune]struct{}{0: {}, '\n': {}, '\n' + 1: {}, 0x110000: {}}
	addProgBounds := func(p *syntax.Prog) {
		for _, inst := range p.Inst {
			switch inst.Op {
			case syntax.InstRune1:
				r := inst.Rune[0]
				boundaries[r] = struct{}{}
				boundaries[r+1] = struct{}{}
			case syntax.InstRune:
				for i := 0; i < len(inst.Rune); i += 2 {
					lo, hi := inst.Rune[i], inst.Rune[i+1]
					boundaries[lo] = struct{}{}
					boundaries[hi+1] = struct{}{}
				}
			case syntax.InstEmptyWidth:
				require.Equal(t, syntax.EmptyOp(0), syntax.EmptyOp(inst.Arg), "%s: empty-width assertions not supported in product DFA", label)
			}
		}
	}
	addProgBounds(p1)
	addProgBounds(p2)

	pts := make([]rune, 0, len(boundaries))
	for r := range boundaries {
		pts = append(pts, r)
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i] < pts[j] })
	alphabet := make([]rune, 0, len(pts))
	for i := 0; i+1 < len(pts); i++ {
		if pts[i] < 0x110000 {
			alphabet = append(alphabet, pts[i])
		}
	}

	epsClosure := func(p *syntax.Prog, seeds []int) (string, bool) {
		vis := make([]bool, len(p.Inst))
		stack := append([]int(nil), seeds...)
		accept := false
		for len(stack) > 0 {
			pc := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if vis[pc] {
				continue
			}
			vis[pc] = true
			inst := p.Inst[pc]
			switch inst.Op {
			case syntax.InstMatch:
				accept = true
			case syntax.InstNop, syntax.InstCapture, syntax.InstEmptyWidth:
				stack = append(stack, int(inst.Out))
			case syntax.InstAlt, syntax.InstAltMatch:
				stack = append(stack, int(inst.Out), int(inst.Arg))
			}
		}
		var sb strings.Builder
		for i, ok := range vis {
			if ok {
				if sb.Len() > 0 {
					sb.WriteByte(',')
				}
				fmt.Fprintf(&sb, "%d", i)
			}
		}
		return sb.String(), accept
	}

	stepNFA := func(p *syntax.Prog, stateKey string, r rune) (string, bool) {
		if stateKey == "" {
			return "", false
		}
		var next []int
		for _, tok := range strings.Split(stateKey, ",") {
			var pc int
			_, _ = fmt.Sscanf(tok, "%d", &pc)
			inst := p.Inst[pc]
			switch inst.Op {
			case syntax.InstRune, syntax.InstRune1, syntax.InstRuneAny, syntax.InstRuneAnyNotNL:
				if inst.MatchRune(r) {
					next = append(next, int(inst.Out))
				}
			}
		}
		return epsClosure(p, next)
	}

	s1, a1 := epsClosure(p1, []int{p1.Start})
	s2, a2 := epsClosure(p2, []int{p2.Start})
	type pair struct {
		k1, k2 string
	}
	type node struct {
		p       pair
		witness string
	}
	require.Equal(t, a1, a2, "%s: empty string acceptance mismatch", label)

	visited := map[pair]bool{{s1, s2}: true}
	queue := []node{{p: pair{s1, s2}, witness: ""}}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, r := range alphabet {
			n1, acc1 := stepNFA(p1, cur.p.k1, r)
			n2, acc2 := stepNFA(p2, cur.p.k2, r)
			if acc1 != acc2 {
				t.Fatalf("[%s] product DFA counterexample %q: origAccept=%v slimAccept=%v",
					label, cur.witness+string(r), acc1, acc2)
			}
			np := pair{n1, n2}
			if !visited[np] {
				visited[np] = true
				queue = append(queue, node{p: np, witness: cur.witness + string(r)})
			}
		}
	}
	t.Logf("[%s] product DFA verified 0 counterexamples (%d reachable product states, %d alphabet classes)", label, len(visited), len(alphabet))
}

func TestRemainingSlimmedPatternsProductDFAAndDifferential(t *testing.T) {
	mainDe, mainErrs := grok.DenormalizePatternsFromMap(originMainPatternMap())
	require.Empty(t, mainErrs)
	slimDe, slimErrs := grok.DenormalizePatternsFromMap(CopyDefaultPatterns())
	require.Empty(t, slimErrs)

	// 1. Exact product-DFA regular-language equivalence proofs (0 counterexamples over all strings!).
	assertProductDFAEquivalent(t, "URIPATH", mainDe["URIPATH"].Denormalized(), slimDe["URIPATH"].Denormalized())
	assertProductDFAEquivalent(t, "MAC", mainDe["MAC"].Denormalized(), slimDe["MAC"].Denormalized())
	assertProductDFAEquivalent(t, "MONTHDAY", mainDe["MONTHDAY"].Denormalized(), slimDe["MONTHDAY"].Denormalized())
	assertProductDFAEquivalent(t, "DAY", mainDe["DAY"].Denormalized(), slimDe["DAY"].Denormalized())
	assertProductDFAEquivalent(t, "ISO8601_SECOND", mainDe["ISO8601_SECOND"].Denormalized(), slimDe["ISO8601_SECOND"].Denormalized())
	assertProductDFAEquivalent(t, "MONTH_inner",
		strings.TrimSuffix(strings.TrimPrefix(origMainMonthPattern, `\b`), `\b`),
		strings.TrimSuffix(strings.TrimPrefix(defaultPatterns["MONTH"], `\b`), `\b`))

	// 2. Exhaustive leftmost-first + continuation-context differential proofs against origin/main.
	t.Run("MONTHDAY_exhaustive_all_digits_and_continuations", func(t *testing.T) {
		corpus := make([]string, 0, 1200)
		corpus = append(corpus, "", "a", "0", "00", "000")
		for i := 0; i < 10; i++ {
			corpus = append(corpus, fmt.Sprintf("%d", i), fmt.Sprintf("x%dy", i))
		}
		for i := 0; i < 100; i++ {
			corpus = append(corpus, fmt.Sprintf("%02d", i), fmt.Sprintf("%02d5", i), fmt.Sprintf("%02d9", i), fmt.Sprintf("x%02dy", i))
		}
		origExpr := mainDe["MONTHDAY"].Denormalized()
		slimExpr := slimDe["MONTHDAY"].Denormalized()
		for _, suffix := range []string{"", "$", "5", "9", "[0-9]", "/"} {
			assertRegexpExactEquivalence(t, "MONTHDAY_suf_"+suffix,
				regexp.MustCompile(`(?P<d>`+origExpr+`)`+suffix),
				regexp.MustCompile(`(?P<d>`+slimExpr+`)`+suffix),
				corpus)
		}
	})

	t.Run("URIPATH_and_URI_differential_and_continuations", func(t *testing.T) {
		corpus := []string{
			"", "/", "//", "///", "/a", "/a/", "/a/b/c", "/a//b///c",
			"/api/v1/orders/123?limit=50&sort=asc",
			"/a/b/foo", "/foo", "prefix /a/b/c suffix", "no-slash-here",
			"https://api.example.com:8443/v1/items?a=1&b=2",
			"http://user:pass@192.168.1.1:80/a/b/c?x=1",
			"http://[2001:db8::1]/path",
			"git+ssh://git@host.example.com./repo/path",
			"https://example.com.",
			"https://example.com./a/b",
		}
		origPath := mainDe["URIPATH"].Denormalized()
		slimPath := slimDe["URIPATH"].Denormalized()
		for _, suf := range []string{"", "/foo", "b", `\?`} {
			assertRegexpExactEquivalence(t, "URIPATH_suf_"+suf,
				regexp.MustCompile(`(?P<p>`+origPath+`)`+suf),
				regexp.MustCompile(`(?P<p>`+slimPath+`)`+suf),
				corpus)
		}
		assertRegexpExactEquivalence(t, "URI",
			regexp.MustCompile(mainDe["URI"].Denormalized()),
			regexp.MustCompile(slimDe["URI"].Denormalized()),
			corpus)
	})

	t.Run("HOSTNAME_differential_and_continuations", func(t *testing.T) {
		lbl63 := strings.Repeat("a", 63)
		lbl64 := strings.Repeat("a", 64)
		corpus := []string{
			"", ".", "..", "-", "-a", "a", "a.", "a..", "a.b", "a.b.", "a.b.-bad",
			"web-01.example.com", "web-01.example.com.", "web-01.example.com.foo",
			"foo.bar.baz:8080", "foo.bar.baz/path", "foo.bar. ",
			lbl63, lbl64, lbl63 + "." + lbl63, lbl64 + ".com", "x." + lbl64,
			"192.168.1.1", "a-b-c.d-e-f.", "prefix a.b. suffix", "a.b.c.d",
		}
		origH := mainDe["HOSTNAME"].Denormalized()
		slimH := slimDe["HOSTNAME"].Denormalized()
		for _, suf := range []string{"", `\.foo`, `\.`, `:80`, `/`, `$`} {
			assertRegexpExactEquivalence(t, "HOSTNAME_suf_"+suf,
				regexp.MustCompile(`(?P<h>`+origH+`)`+suf),
				regexp.MustCompile(`(?P<h>`+slimH+`)`+suf),
				corpus)
		}
	})

	t.Run("MAC_DAY_HTTPDATE_SYSLOG_ISO8601_composites", func(t *testing.T) {
		corpus := []string{
			"", "00:1a:2b:3c:4d:5e", "00-1A-2B-3C-4D-5E", "001a.2b3c.4d5e",
			"00:1a-2b:3c-4d:5e", "zz:1a:2b:3c:4d:5e", "001a.2b3c.4d5",
			"Mon", "Monday", "Tue", "Tuesday", "Wed", "Wednesday", "Thu", "Thursday",
			"Fri", "Friday", "Sat", "Saturday", "Sun", "Sunday", "Tueday", "Thuday", "Satday",
			"15/Jun/2026:13:55:36 -0700", "01/Jan/2026:00:00:00 +0800", "31/Dec/2026:23:59:59 +0000",
			"02/Februar/2026:01:02:03 +0000", "03/März/2026:01:02:03 +0000",
			"Jun 15 13:55:36", "May  2 04:05:06", "Oct 31 23:59:59",
			"2026-06-15T13:55:36.123Z", "2026-06-15 13:55:60+08:00", "60", "59.123", "00",
			"Jun 15 13:55:36 web-01.example.com sshd[1234]: Accepted publickey",
			"Jun 15 13:55:36 <1.2> 192.168.1.50 nginx: started",
			`192.168.1.50 - frank [15/Jun/2026:13:55:36 -0700] "GET /api/v1/orders?limit=50 HTTP/1.1" 200 2326 "https://example.com/shop" "Mozilla/5.0"`,
			`[Mon Jun 15 13:55:36 2026] [core:error] [pid 1234:tid 5678] [client 192.168.1.50:54321] AH00126: failed`,
			`[2026-06-15T13:55:36.123Z] "GET /api/v1/orders?limit=50 HTTP/1.1" 200 - 0 1234 15 12 "10.0.0.1" "curl/8.6" "req-1" "example.com" "svc"`,
		}
		for _, name := range []string{
			"MAC", "DAY", "MONTH", "ISO8601_SECOND",
			"HTTPDATE", "SYSLOGTIMESTAMP", "TIMESTAMP_ISO8601",
			"SYSLOGBASE", "COMMONAPACHELOG", "COMBINEDAPACHELOG",
			"HTTPD_ERRORLOG", "COMMONENVOYACCESSLOG",
		} {
			assertRegexpExactEquivalence(t, name,
				regexp.MustCompile(mainDe[name].Denormalized()),
				regexp.MustCompile(slimDe[name].Denormalized()),
				corpus)
		}
	})

	// 3. Verify NFA NumInst strictly decreased vs origin/main for every slimmed pattern & composite.
	for _, name := range []string{
		"URIPATH", "MAC", "HOSTNAME", "MONTH", "MONTHDAY", "DAY", "ISO8601_SECOND",
		"HTTPDATE", "SYSLOGTIMESTAMP", "TIMESTAMP_ISO8601", "URI", "IPORHOST",
		"SYSLOGBASE", "COMMONAPACHELOG", "COMBINEDAPACHELOG", "HTTPD_ERRORLOG", "COMMONENVOYACCESSLOG",
	} {
		before := nfaNumInst(t, mainDe[name].Denormalized())
		after := nfaNumInst(t, slimDe[name].Denormalized())
		assert.Less(t, after, before, "%s NFA NumInst must decrease vs origin/main (before=%d after=%d)", name, before, after)
	}
}

func BenchmarkRemainingSlimmedPatternsVsOriginMain(b *testing.B) {
	mainDe, mainErrs := grok.DenormalizePatternsFromMap(originMainPatternMap())
	if len(mainErrs) > 0 {
		b.Fatal(mainErrs)
	}
	slimDe, slimErrs := grok.DenormalizePatternsFromMap(CopyDefaultPatterns())
	if len(slimErrs) > 0 {
		b.Fatal(slimErrs)
	}

	cases := []struct {
		name    string
		pattern string
		input   string
	}{
		{"HTTPDATE_Match", "HTTPDATE", "15/Jun/2026:13:55:36 -0700"},
		{"SYSLOGTIMESTAMP_Match", "SYSLOGTIMESTAMP", "Jun 15 13:55:36"},
		{"SYSLOGTIMESTAMP_Mismatch", "SYSLOGTIMESTAMP", "not a valid syslog timestamp 1234567890"},
		{"URI_Match", "URI", "https://api.example.com:8443/v1/orders/123?env=prod&limit=10"},
		{"MAC_Match", "MAC", "00:1a:2b:3c:4d:5e"},
		{"URIPATH_Match", "URIPATH", "/api/v1/orders/12345/items"},
		{"COMMONAPACHELOG_Match", "COMMONAPACHELOG", `192.168.1.50 - frank [15/Jun/2026:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.0" 200 2326`},
		{"COMBINEDAPACHELOG_Match", "COMBINEDAPACHELOG", `192.168.1.50 - frank [15/Jun/2026:13:55:36 -0700] "GET /api/v1/orders?limit=50 HTTP/1.1" 200 2326 "https://example.com/shop" "Mozilla/5.0"`},
	}

	for _, tc := range cases {
		origRe := regexp.MustCompile(mainDe[tc.pattern].Denormalized())
		slimRe := regexp.MustCompile(slimDe[tc.pattern].Denormalized())
		b.Run(tc.name+"/Before", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = origRe.FindStringSubmatchIndex(tc.input)
			}
		})
		b.Run(tc.name+"/After", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = slimRe.FindStringSubmatchIndex(tc.input)
			}
		})
	}
}
