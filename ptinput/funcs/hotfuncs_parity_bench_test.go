// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package funcs

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	plengine "github.com/GuanceCloud/platypus/pkg/engine"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/araddon/dateparse"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// refOriginMainTimestampHandle is the exact origin/main (e53b5ad) TimestampHandle
// logic kept solely as the differential oracle for deterministic date dispatch.
func refOriginMainTimestampHandle(value, tz string) (int64, error) {
	timezone, err := loadLocationCached(tz)
	if err != nil {
		return 0, err
	}
	if unixTime, ok := parseFastISO8601(value, timezone); ok {
		return unixTime, nil
	}
	if unixTime, err := refOriginMainParseDatePattern(value, timezone); err == nil {
		return unixTime, nil
	}
	t, err := dateparse.ParseIn(value, timezone)
	if err != nil {
		return 0, err
	}
	return t.UnixNano(), nil
}

func refOriginMainParseDatePattern(value string, loc *time.Location) (int64, error) {
	n := len(value)
	if n < 15 {
		return 0, errDateNoMatch
	}
	c0 := value[0]
	if isASCIILetter(c0) {
		if n >= 30 && value[3] == ' ' && value[n-5] == ' ' && value[n-12] == '.' {
			if tm, err := time.ParseInLocation("Mon Jan 2 15:04:05.000000 2006", value, loc); err == nil {
				return tm.UnixNano(), nil
			}
		}
		return 0, errDateNoMatch
	}
	if !isASCIIDigit(c0) {
		return 0, errDateNoMatch
	}
	if n >= 26 && value[2] == '/' && value[6] == '/' && value[11] == ':' && value[14] == ':' && value[17] == ':' && value[20] == ' ' {
		if tm, err := time.ParseInLocation("02/Jan/2006:15:04:05 -0700", value, loc); err == nil {
			return tm.UnixNano(), nil
		}
	}
	if value[2] == ' ' && isASCIIDigit(value[1]) && value[n-4] == '.' && value[n-7] == ':' && value[n-10] == ':' {
		if n >= 24 {
			if tm, err := time.ParseInLocation("02 Jan 2006 15:04:05.000", value, loc); err == nil {
				return tm.UnixNano(), nil
			}
		}
		if n >= 19 {
			var buf [48]byte
			b := append(buf[:0], value...)
			b = append(b, ' ')
			b = strconv.AppendInt(b, int64(time.Now().Year()), 10)
			if tm, err := time.ParseInLocation("02 Jan 15:04:05.000 2006", string(b), loc); err == nil {
				return tm.UnixNano(), nil
			}
		}
	}
	if value[6] == ' ' && value[n-3] == ':' && value[n-6] == ':' &&
		isASCIIDigit(value[1]) && isASCIIDigit(value[2]) && isASCIIDigit(value[3]) && isASCIIDigit(value[4]) && isASCIIDigit(value[5]) {
		if tm, err := time.ParseInLocation("060102 15:04:05", value, loc); err == nil {
			return tm.UnixNano(), nil
		}
	}
	if n >= 21 && value[4] == '/' && value[7] == '/' && value[10] == ' ' && value[n-3] == ':' && value[n-6] == ':' {
		if tm, err := time.ParseInLocation("2006/01/02 - 15:04:05", value, loc); err == nil {
			return tm.UnixNano(), nil
		}
	}
	if n >= 27 && value[4] == '-' && value[7] == '-' && value[10] == ' ' && value[n-8] == '.' && strings.HasSuffix(value, " UTC") {
		if tm, err := time.ParseInLocation("2006-01-02 15:04:05.000 UTC", value, loc); err == nil {
			return tm.UnixNano(), nil
		}
	}
	return 0, errDateNoMatch
}

func TestDateDispatchExactParity(t *testing.T) {
	origLocal := time.Local
	time.Local = time.FixedZone("CST", 8*3600)
	defer func() { time.Local = origLocal }()

	inputs := []string{
		// ISO8601 / RFC3339 / SQL
		"2026-06-15T10:20:30Z",
		"2026-06-15T10:20:30z",
		"2026-06-15T10:20:30.1Z",
		"2026-06-15T10:20:30.123456789Z",
		"2026-06-15T10:20:30+08:00",
		"2026-06-15T10:20:30-0500",
		"2026-06-15T10:20:30.500+09:30",
		"2026-06-15 10:20:30",
		"2026-06-15 10:20:30.123",
		"2026-06-15 10:20:30,787",
		"2026-06-15 10:20:30 +0800",
		"2026-06-15 10:20:30 -07:00",
		"2026-06-15 10:20:30+00:00",
		"2026-06-15 10:20",
		"2026-06-15T10:20",
		"2026-06-15",
		"2026-06",
		// PostgreSQL & Go time.String()
		"2021-12-02 11:55:34.000 UTC",
		"2021-12-02 11:55:34.1 UTC",
		"2021-12-02 11:55:34.123456 UTC",
		"2021-12-02 11:55:34 UTC",
		"2021-12-02 11:55:34 GMT",
		"2021-12-02 11:55:34 CST",
		"2021-12-02 11:55:43 +0800 UTC",
		"2021-12-02 11:55:43.257000000 +0000 UTC",
		"2021-12-02 11:55:43 +0800 GMT m=+0.000000001",
		"2021-12-02 11:55:43.0001 +0800 GMT m=+0.000000001",
		"2021-12-02 11:55:43 +0800 +08",
		"2021-12-02 11:55:43 +0800 +0800",
		"2021-12-02 11:55:43.000 +0300 +03",
		// Nginx / Apache HTTPDATE
		"02/Dec/2021:11:55:34 +0800",
		"15/Jun/2026:13:55:36 -0700",
		"29/Feb/2020:23:59:59 +0000",
		"02/dec/2021:11:55:34 +0800",
		"29/Feb/2021:23:59:59 +0000",
		"02/Foo/2021:11:55:34 +0800",
		"02/Dec/2021:11:55:34 +2500",
		// Redis
		"02 Dec 2021 12:55:34.000",
		"14 May 2019 19:11:40.164",
		"02 Dec 11:55:34.000",
		"14 May 19:11:40.16",
		// MySQL
		"211202 11:55:34",
		"680101 00:00:00",
		"690101 00:00:00",
		"000229 12:00:00",
		"210229 12:00:00",
		// Gin & slash/colon/dot dates
		"2021/12/02 - 11:55:34",
		"1970/01/01 - 00:00:00",
		"1969/12/31 - 23:59:59",
		"2021/02/29 - 11:55:34",
		"2021/12/02",
		"2021/12/02 11:55",
		"2021/12/02 11:55:43",
		"2021/12/02 11:55:43.3186369",
		"12/02/2021",
		"12/02/2021 11:55",
		"12/02/2021 11:55:43",
		"12/02/2021 11:55:43.9999999",
		"12/02/2021 11:55:43 AM",
		"2021:12:02",
		"2021:12:02 11:55",
		"2021:12:02 11:55:43",
		"2021:12:02 11:55:43.89555",
		"2021.12",
		"2021.12.02",
		// Apache error, RFC1123Z, RubyDate, ANSIC
		"Tue May 18 06:25:05.176170 2021",
		"Tue Dec 2 11:55:34.000000 2021",
		"Tue Dec  2 11:55:34.000000 2021",
		"Tue Dec 02 11:55:34.000000 2021",
		"Tue, 02 Dec 2021 11:55:34 +0800",
		"Tue, 2 Dec 2021 11:55:34 +0800",
		"Tue, 02 Dec 2021 11:55:34 CST",
		"Tue Dec 02 11:55:34 +0800 2021",
		"Tue Dec  2 11:55:34 +0800 2021",
		"Tue Dec  2 11:55:34 2021",
		"Tue Dec 02 11:55:34 2021",
		"Tue Dec  2 11:55:34 CST 2021",
		// Pure digit epochs & compact dates
		"2021",
		"20211202",
		"20211202115543",
		"20219999999999",
		"1638417343",
		"0000000000",
		"1638417343001",
		"1638417343001002",
		"1638417343001002003",
		"9999999999999999999",
		// Exotic fallback formats
		"2021年12月02日",
		"Dec 2, 2021 11:55:34 AM",
		"Dec 2, '21",
		"December 2th, 2021",
		"2021-Dec-02",
		"2021-12-2T11:55:43+08:00",
		"2021-12-2 11:55:43,212",
		// Invalid / malformed / boundary
		"",
		"1",
		"123",
		"12345",
		"123456789",
		"not a date at all",
		"2021-02-29T00:00:00Z",
		"2020-02-29T00:00:00Z",
		"2021-13-01 00:00:00",
		"2021-00-01 00:00:00",
		"2021-01-32 00:00:00",
		"2021-01-01 24:00:00",
		"2021-01-01 00:60:00",
		"2021-01-01 00:00:60",
		"2021-01-01T00:00:00.1234567890Z",
		"2021-01-01T00:00:00.",
		"2021-01-01 00:00:00 +0800 2021",
	}

	tzList := []string{"", "UTC", "Asia/Shanghai", "Asia/Tokyo", "America/New_York", "+8", "-5:30", "+99"}
	for _, tz := range tzList {
		for _, in := range inputs {
			want, wantErr := refOriginMainTimestampHandle(in, tz)
			got, gotErr := TimestampHandle(in, tz)
			if (wantErr == nil) != (gotErr == nil) {
				t.Errorf("TimestampHandle(%q, %q) err parity mismatch: wantErr=%v gotErr=%v (want=%d got=%d)",
					in, tz, wantErr, gotErr, want, got)
				continue
			}
			if wantErr == nil && want != got {
				t.Errorf("TimestampHandle(%q, %q) value mismatch: want=%d got=%d", in, tz, want, got)
			}
		}
	}
}

func TestMultiSpaceDatePatternParity(t *testing.T) {
	origLocal := time.Local
	time.Local = time.FixedZone("CST", 8*3600)
	defer func() { time.Local = origLocal }()

	inputs := []string{
		// HTTP multi-space
		"02/Jan/2006:15:04:05  -0700",
		"02/Jan/2006:15:04:05   +0800",
		// Redis with year multi-space
		"14 May  2019 19:11:40.164",
		"14  May 2019 19:11:40.164",
		"14 May 2019  19:11:40.164",
		// Redis without year multi-space (including padding to >=24 chars)
		"14 May  19:11:40.164",
		"14  May 19:11:40.164",
		"14 May      19:11:40.164",
		// MySQL multi-space
		"240229  14:14:20",
		"171113   14:14:20",
		// Gin multi-space
		"2021/02/27  - 14:14:20",
		"2021/02/27 -  14:14:20",
		"2021/02/27  -  14:14:20",
		// PostgreSQL UTC multi-space
		"2021-05-27  06:54:14.760 UTC",
		"2021-05-27   06:54:14.760 UTC",
		// Apache error log multi-space
		"Tue May 18  06:25:05.176170 2021",
		"Tue  May 18 06:25:05.176170 2021",
		"Tue May 8  06:25:05.176170 2021",
		"Tue  May 8 06:25:05.176170 2021",
		"Tue May  8  06:25:05.176170 2021",
	}

	for _, tz := range []string{"UTC", "Asia/Shanghai", "America/New_York", ""} {
		loc, err := loadLocationCached(tz)
		require.NoError(t, err)
		for _, in := range inputs {
			wantP, wantPErr := refOriginMainParseDatePattern(in, loc)
			gotP, gotPErr := parseDatePattern(in, loc)
			require.NoError(t, wantPErr, "expected origin/main parseDatePattern to match %q (%s)", in, tz)
			require.NoError(t, gotPErr, "parseDatePattern(%q, %q) unexpected err", in, tz)
			assert.Equal(t, wantP, gotP, "parseDatePattern(%q, %q) mismatch", in, tz)

			want, wantErr := refOriginMainTimestampHandle(in, tz)
			got, gotErr := TimestampHandle(in, tz)
			require.NoError(t, wantErr, "expected origin/main TimestampHandle to match %q (%s)", in, tz)
			require.NoError(t, gotErr, "TimestampHandle(%q, %q) unexpected err", in, tz)
			assert.Equal(t, want, got, "TimestampHandle(%q, %q) mismatch", in, tz)
		}
	}
}

func TestParseTimeWithLayoutExactParity(t *testing.T) {
	sh, err := time.LoadLocation("Asia/Shanghai")
	require.NoError(t, err)
	ny, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	layouts := []string{
		time.RFC3339,
		time.RFC3339Nano,
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05.000",
		"2006-01-02T15:04:05.000000Z",
		"2006-01-02T15:04:05.000Z",
		"02/Jan/2006:15:04:05 -0700",
		"02/Jan/2006:15:04:05",
		"Mon Jan 2 15:04:05 2006",
	}
	values := []string{
		"2021-07-20T12:33:33Z",
		"2021-07-20T12:33:33.095243Z",
		"2021-07-20T12:33:33.095Z",
		"2021-07-20T12:33:33+08:00",
		"2021-07-20T12:33:33.123456789-04:00",
		"2021-07-20 12:33:33",
		"2021-07-20T12:33:33",
		"2021-07-20 12:33:33.095",
		"2021-07-20 12:33:33.09",
		"02/Dec/2021:11:55:34 +0800",
		"02/dec/2021:11:55:34 -0700",
		"02/Dec/2021:11:55:34",
		"29/Feb/2020:11:55:34 +0000",
		"29/Feb/2021:11:55:34 +0000",
		"Tue Jul 20 12:33:33 2021",
		"invalid",
		"",
	}
	for _, loc := range []*time.Location{time.UTC, sh, ny} {
		for _, layout := range layouts {
			for _, val := range values {
				wantT, wantErr := time.ParseInLocation(layout, val, loc)
				got, gotErr := parseTimeWithLayout(layout, val, loc)
				if (wantErr == nil) != (gotErr == nil) {
					t.Errorf("parseTimeWithLayout(%q, %q, %v) err mismatch: wantErr=%v gotErr=%v", layout, val, loc, wantErr, gotErr)
					continue
				}
				if wantErr == nil && wantT.UnixNano() != got {
					t.Errorf("parseTimeWithLayout(%q, %q, %v) value mismatch: want=%d got=%d", layout, val, loc, wantT.UnixNano(), got)
				}
			}
		}
	}
}

func TestUserAgentShardedCacheBoundsTruncationAndRace(t *testing.T) {
	// 1. Bounded eviction: inserting 10,000 distinct UAs never exceeds uaCacheCapacity.
	c := newShardedReadOnlyUACache(uaCacheCapacity)
	for i := 0; i < 10000; i++ {
		ua := fmt.Sprintf("Mozilla/5.0 (Linux; Android 13) Chrome/%d.0.0.0 Safari/537.36", i)
		c.Set(ua, parseUserAgentRaw(ua))
	}
	total := 0
	for i := range c.shards {
		c.shards[i].mu.Lock()
		assert.LessOrEqual(t, len(c.shards[i].items), c.shards[i].cap)
		assert.Equal(t, len(c.shards[i].items), len(c.shards[i].ring))
		total += len(c.shards[i].items)
		c.shards[i].mu.Unlock()
	}
	assert.LessOrEqual(t, total, uaCacheCapacity)

	// 2. >4 KiB bypass and >64 KiB UTF-8 truncation parity with raw parseUserAgentBounded.
	ua5K := "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Chrome/120.0 " + strings.Repeat("a", 5000)
	ua70K := "Mozilla/5.0 (Windows NT 10.0) Chrome/121.0 " + strings.Repeat("中", 25000) // > 64 KiB multi-byte UTF-8
	for _, raw := range []string{
		"",
		"curl/8.6.0",
		"Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 Mobile/15E148 Safari/604.1",
		ua5K,
		ua70K,
	} {
		got := parseUserAgentCached(raw)
		want := parseUserAgentRaw(raw)
		assert.Equal(t, want, got)
	}

	// 3. Concurrent read/write stress under -race.
	var wg sync.WaitGroup
	hotUAs := []string{
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36",
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:121.0) Gecko/20100101 Firefox/121.0",
		"Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)",
		"curl/8.6.0",
	}
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 400; i++ {
				if i%5 == 0 {
					u := fmt.Sprintf("CustomAgent/%d.%d", id, i)
					p := parseUserAgentCached(u)
					if p.browser == "" {
						t.Errorf("unexpected empty browser for %q", u)
					}
				} else {
					u := hotUAs[i%len(hotUAs)]
					p := parseUserAgentCached(u)
					if p.browser == "" {
						t.Errorf("unexpected empty browser for %q", u)
					}
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestSmallMapAndHotFuncsLegacyVsVMOracleParity(t *testing.T) {
	fixedTime := time.Date(2026, 6, 15, 10, 30, 0, 0, time.UTC)

	// Build a 16-key JSON object (>12 keys to exercise AllocSmallMap transparent promotion)
	// plus duplicate key override and nested small/large maps & lists.
	largeObjParts := make([]string, 0, 18)
	for i := 0; i < 16; i++ {
		largeObjParts = append(largeObjParts, fmt.Sprintf(`"k%02d":%d`, i, i))
	}
	largeObjParts = append(largeObjParts, `"k00":999`, `"nested":{"a":"x","b":[1,2,3]}`)
	largeJSON := "{" + strings.Join(largeObjParts, ",") + "}"

	// Build a URL with >12 query params + repeated keys + encoded chars + semicolon ignored.
	largeQueryParts := make([]string, 0, 18)
	for i := 0; i < 15; i++ {
		largeQueryParts = append(largeQueryParts, fmt.Sprintf("p%02d=v%02d", i, i))
	}
	largeQueryParts = append(largeQueryParts, "p00=extra", "p00=third", "semi=1;2", "enc=hello%20world")
	largeURL := "https://api.example.com:8443/v1/items?" + strings.Join(largeQueryParts, "&")

	cases := []struct {
		name   string
		script string
		fields map[string]any
	}{
		{
			name:   "load_json_empty_and_small",
			script: `e = load_json("{}"); d = load_json(_); add_key(el, len(e)); add_key(uid, d["user"]["id"]); add_key(nm, d["user"]["name"]); add_key(ok, d["ok"])`,
			fields: map[string]any{"message": `{"user":{"id":42,"name":"alice"},"ok":true}`},
		},
		{
			name:   "load_json_promote_over_12_keys_and_dup_key",
			script: `d = load_json(_); add_key(n, len(d)); add_key(k00, d["k00"]); add_key(k15, d["k15"]); add_key(na, d["nested"]["a"]); add_key(nl, len(d["nested"]["b"]))`,
			fields: map[string]any{"message": largeJSON},
		},
		{
			name:   "url_parse_small_and_repeated_and_prefix",
			script: `u = url_parse(raw, "u_"); add_key(s, u["u_scheme"]); add_key(h, u["u_host"]); add_key(p, u["u_port"]); add_key(pa, u["u_path"]); add_key(t, u["u_params"]["tag"]); add_key(q, u["u_params"]["q"])`,
			fields: map[string]any{"raw": "https://api.example.com:8443/v1/search?tag=a&tag=b&q=hello+world"},
		},
		{
			name:   "url_parse_empty_query",
			script: `u = url_parse(raw); add_key(h, u["host"]); add_key(pn, len(u["params"]))`,
			fields: map[string]any{"raw": "https://example.com/health"},
		},
		{
			name:   "url_parse_promote_over_12_query_params",
			script: `u = url_parse(raw); add_key(pn, len(u["params"])); add_key(p00, u["params"]["p00"]); add_key(p14, u["params"]["p14"]); add_key(enc, u["params"]["enc"])`,
			fields: map[string]any{"raw": largeURL},
		},
		{
			name:   "pt_kvs_set_map_small_and_large_no_getmap_promotion",
			script: `d = load_json(_); n1 = pt_kvs_set_map(d, include_keys=["k00", "k15"]); n2 = pt_kvs_set_map({"a": 1, "b": "two", "p_1": true}, key_patterns=["p_*"]); add_key(tot, n1 + n2)`,
			fields: map[string]any{"message": largeJSON},
		},
		{
			name:   "user_agent_no_prefix_and_static_prefix_and_dyn_prefix",
			script: `user_agent(ua); user_agent(ua, "s_"); p = "d_"; user_agent(ua, p)`,
			fields: map[string]any{"ua": "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"},
		},
		{
			name:   "default_time_and_with_fmt_and_parse_date",
			script: `default_time(t1); default_time(t2, "Asia/Tokyo"); default_time_with_fmt(t3, "02/Jan/2006:15:04:05 -0700", "Asia/Tokyo"); parse_date(t4, yy="2026", MM="Jun", dd="15", hh="10", mm="30", ss="45", ms="123", zone="+8")`,
			fields: map[string]any{
				"t1": "15/Jun/2026:10:20:30 +0800",
				"t2": "14 May 2019 19:11:40.164",
				"t3": "02/Dec/2021:12:55:34 +0900",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			legScripts, legErrs := plengine.ParseScript(map[string]string{"t.p": tc.script}, FuncsMap, FuncsCheckMap)
			require.Nil(t, legErrs["t.p"])
			vmProg, err := vm.CompileSource("t.p", tc.script, vm.CompileOptions{
				Profile:  vm.ProfilePipelineV1,
				Registry: DefaultPipelineVMRegistry(),
			})
			require.NoError(t, err)
			keys := append(append([]string{}, vmProg.Keys...), vmProg.OutputKeys...)
			schema := ptinput.NewFieldSchema(keys...)
			BindVMProgramSchema(vmProg, schema)

			makeRawPt := func() *point.Point {
				return point.NewPoint("m", point.NewKVs(tc.fields), point.WithTime(fixedTime))
			}

			legPt := ptinput.PtWrap(point.Logging, makeRawPt())
			if errR := legScripts["t.p"].Run(legPt, nil); errR != nil {
				t.Fatal(errR)
			}

			vmRawPt := makeRawPt()
			pv := ptinput.AcquirePointView()
			defer ptinput.ReleasePointView(pv)
			pv.Bind(vmRawPt, point.Logging, schema)
			v := vm.Acquire()
			defer vm.Release(v)
			require.NoError(t, v.Execute(vmProg, vm.ExecOptions{
				Input:         pv,
				SlotInput:     pv.SlotInput(),
				HostPoint:     pv,
				LegacyV1Funcs: DefaultPipelineLegacyV1Dispatch(),
			}))
			pv.Commit()

			legMap := legPt.Point().InfluxFields()
			vmMap := vmRawPt.InfluxFields()
			assert.Equal(t, legMap, vmMap)
		})
	}
}

func BenchmarkHotFuncsDateDispatch(b *testing.B) {
	cases := []struct {
		name string
		val  string
		tz   string
	}{
		{"HTTPDATE", "15/Jun/2026:10:20:30 +0800", ""},
		{"ISO8601_Z", "2026-06-15T10:20:30.123456Z", ""},
		{"Redis_WithYear", "14 May 2019 19:11:40.164", "Asia/Tokyo"},
		{"Redis_NoYear", "14 May 19:11:40.164", "UTC"},
		{"MySQL", "211202 11:55:34", "UTC"},
		{"Gin", "2021/12/02 - 11:55:34", "UTC"},
		{"Postgres_UTC", "2021-12-02 11:55:34.000 UTC", "Asia/Shanghai"},
		{"ApacheError", "Tue May 18 06:25:05.176170 2021", "UTC"},
		{"RFC1123Z", "Tue, 02 Dec 2021 11:55:34 +0800", ""},
		{"GoTimeString", "2021-12-02 11:55:43.0001 +0800 GMT m=+0.000000001", ""},
		{"UnixMillis", "1638417343001", ""},
		{"SlashDateTime", "2021/12/02 11:55:43", "UTC"},
	}

	for _, tc := range cases {
		b.Run(tc.name+"/Before_OriginMain", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := refOriginMainTimestampHandle(tc.val, tc.tz); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(tc.name+"/After_Direct", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := TimestampHandle(tc.val, tc.tz); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkHotFuncsUserAgentPipeline(b *testing.B) {
	fixedTime := time.Date(2026, 6, 15, 10, 30, 0, 0, time.UTC)
	uaStr := "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"
	script := `user_agent(agent)`

	legScripts, legErrs := plengine.ParseScript(map[string]string{"ua.p": script}, FuncsMap, FuncsCheckMap)
	if legErrs["ua.p"] != nil {
		b.Fatal(legErrs["ua.p"])
	}
	vmProg, err := vm.CompileSource("ua.p", script, vm.CompileOptions{
		Profile:  vm.ProfilePipelineV1,
		Registry: DefaultPipelineVMRegistry(),
	})
	if err != nil {
		b.Fatal(err)
	}
	keys := append(append([]string{}, vmProg.Keys...), vmProg.OutputKeys...)
	schema := ptinput.NewFieldSchema(keys...)
	BindVMProgramSchema(vmProg, schema)
	dispatch := DefaultPipelineLegacyV1Dispatch()

	b.Run("RawParse_Uncached", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = parseUserAgentRaw(uaStr)
		}
	})
	b.Run("Cached_Hit", func(b *testing.B) {
		_ = parseUserAgentCached(uaStr)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = parseUserAgentCached(uaStr)
		}
	})
	b.Run("Cached_Hit_Parallel", func(b *testing.B) {
		_ = parseUserAgentCached(uaStr)
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				_ = parseUserAgentCached(uaStr)
			}
		})
	})
	b.Run("Pipeline_Legacy", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			rawPt := point.NewPoint("nginx", point.NewKVs(map[string]any{"agent": uaStr}), point.WithTime(fixedTime))
			pt := ptinput.PtWrap(point.Logging, rawPt)
			if err := legScripts["ua.p"].Run(pt, nil); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Pipeline_VM_PointView", func(b *testing.B) {
		pv := ptinput.AcquirePointView()
		defer ptinput.ReleasePointView(pv)
		v := vm.Acquire()
		defer vm.Release(v)
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			rawPt := point.NewPoint("nginx", point.NewKVs(map[string]any{"agent": uaStr}), point.WithTime(fixedTime))
			pv.Bind(rawPt, point.Logging, schema)
			if err := v.Execute(vmProg, vm.ExecOptions{
				Input:         pv,
				SlotInput:     pv.SlotInput(),
				HostPoint:     pv,
				LegacyV1Funcs: dispatch,
			}); err != nil {
				b.Fatal(err)
			}
			pv.Commit()
		}
	})
}
