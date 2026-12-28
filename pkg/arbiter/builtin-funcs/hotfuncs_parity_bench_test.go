// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package funcs

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/araddon/dateparse"
)

func refArbiterOriginMainTimestampHandle(value, tz string) (int64, error) {
	if len(value) > maxParseDateInputBytes {
		return 0, errDateNoMatch
	}
	timezone, err := loadLocationCached(tz)
	if err != nil {
		return 0, err
	}
	if unixTime, ok := parseFastISO8601(value, timezone); ok {
		return unixTime, nil
	}
	if unixTime, err := refArbiterParseDatePattern(value, timezone); err == nil {
		return unixTime, nil
	}
	t, err := dateparse.ParseIn(value, timezone)
	if err != nil {
		return 0, err
	}
	return t.UnixNano(), nil
}

func refArbiterParseDatePattern(value string, loc *time.Location) (int64, error) {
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

func TestArbiterDateDispatchExactParity(t *testing.T) {
	origLocal := time.Local
	time.Local = time.FixedZone("CST", 8*3600)
	defer func() { time.Local = origLocal }()

	inputs := []string{
		"2026-06-15T10:20:30Z",
		"2026-06-15T10:20:30.123456+08:00",
		"2026-06-15 10:20:30",
		"2026-06-15 10:20:30,787",
		"2026-06-15 10:20",
		"2026-06-15",
		"2026-06",
		"2021-12-02 11:55:34.000 UTC",
		"2021-12-02 11:55:43 +0800 UTC",
		"2021-12-02 11:55:43.0001 +0800 GMT m=+0.000000001",
		"2021-12-02 11:55:43 +0800 +08",
		"02/Dec/2021:11:55:34 +0800",
		"15/Jun/2026:13:55:36 -0700",
		"02 Dec 2021 12:55:34.000",
		"02 Dec 11:55:34.000",
		"211202 11:55:34",
		"690101 00:00:00",
		"2021/12/02 - 11:55:34",
		"2021/12/02 11:55:43",
		"12/02/2021 11:55:43.9999999",
		"2021:12:02 11:55:43",
		"2021.12.02",
		"Tue May 18 06:25:05.176170 2021",
		"Tue Dec  2 11:55:34.000000 2021",
		"Tue, 02 Dec 2021 11:55:34 +0800",
		"Tue, 2 Dec 2021 11:55:34 +0800",
		"Tue Dec 02 11:55:34 +0800 2021",
		"Tue Dec  2 11:55:34 2021",
		"2021",
		"20211202",
		"20211202115543",
		"1638417343",
		"1638417343001",
		"1638417343001002",
		"1638417343001002003",
		"2021年12月02日",
		"Dec 2, 2021 11:55:34 AM",
		"",
		"not-a-date",
		"2021-02-29T00:00:00Z",
		strings.Repeat("1", maxParseDateInputBytes+10),
	}

	for _, tz := range []string{"", "UTC", "Asia/Shanghai", "Asia/Tokyo", "+8", "-5:30", "+99"} {
		for _, in := range inputs {
			want, wantErr := refArbiterOriginMainTimestampHandle(in, tz)
			got, gotErr := TimestampHandle(in, tz)
			if (wantErr == nil) != (gotErr == nil) {
				t.Errorf("TimestampHandle(%q, %q) err parity mismatch: wantErr=%v gotErr=%v", in, tz, wantErr, gotErr)
				continue
			}
			if wantErr == nil && want != got {
				t.Errorf("TimestampHandle(%q, %q) value mismatch: want=%d got=%d", in, tz, want, got)
			}
		}
	}
}

func TestArbiterMultiSpaceDatePatternParity(t *testing.T) {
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
		if err != nil {
			t.Fatalf("loadLocationCached(%q): %v", tz, err)
		}
		for _, in := range inputs {
			wantP, wantPErr := refArbiterParseDatePattern(in, loc)
			gotP, gotPErr := parseDatePattern(in, loc)
			if wantPErr != nil || gotPErr != nil || wantP != gotP {
				t.Errorf("parseDatePattern(%q, %q) mismatch: want=(%d, %v) got=(%d, %v)", in, tz, wantP, wantPErr, gotP, gotPErr)
			}

			want, wantErr := refArbiterOriginMainTimestampHandle(in, tz)
			got, gotErr := TimestampHandle(in, tz)
			if wantErr != nil || gotErr != nil || want != got {
				t.Errorf("TimestampHandle(%q, %q) mismatch: want=(%d, %v) got=(%d, %v)", in, tz, want, wantErr, got, gotErr)
			}
		}
	}
}

func BenchmarkArbiterHotFuncsDateDispatch(b *testing.B) {
	cases := []struct {
		name string
		val  string
		tz   string
	}{
		{"HTTPDATE", "15/Jun/2026:10:20:30 +0800", ""},
		{"ISO8601_Z", "2026-06-15T10:20:30.123456Z", ""},
		{"Redis_WithYear", "14 May 2019 19:11:40.164", "Asia/Tokyo"},
		{"Gin", "2021/12/02 - 11:55:34", "UTC"},
		{"RFC1123Z", "Tue, 02 Dec 2021 11:55:34 +0800", ""},
		{"UnixMillis", "1638417343001", ""},
	}
	for _, tc := range cases {
		b.Run(tc.name+"/Before_OriginMain", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := refArbiterOriginMainTimestampHandle(tc.val, tc.tz); err != nil {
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
