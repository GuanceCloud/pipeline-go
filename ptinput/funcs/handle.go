// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"reflect"
	"strconv"
	"sync"
	"time"

	"github.com/GuanceCloud/pipeline-go/ptinput/ipdb"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/araddon/dateparse"
	conv "github.com/spf13/cast"
	"github.com/tidwall/gjson"
)

func UrldecodeHandle(path string) (string, error) {
	params, err := url.QueryUnescape(path)
	if err != nil {
		return "", err
	}

	return params, nil
}

func UserAgentHandle(str string) (map[string]interface{}, map[string]ast.DType) {
	res := make(map[string]interface{}, 8)
	retType := make(map[string]ast.DType, 8)

	parsed := parseUserAgentCached(str)

	res["isMobile"] = parsed.isMobile
	retType["isMobile"] = ast.Bool

	res["isBot"] = parsed.isBot
	retType["isBot"] = ast.Bool

	res["os"] = parsed.os
	retType["os"] = ast.String

	res["browser"] = parsed.browser
	retType["browser"] = ast.String

	res["browserVer"] = parsed.browserVer
	retType["browserVer"] = ast.String

	res["engine"] = parsed.engine
	retType["engine"] = ast.String
	res["engineVer"] = parsed.engineVer
	retType["engineVer"] = ast.String
	res["ua"] = parsed.ua
	retType["ua"] = ast.String
	return res, retType
}

func GeoIPHandle(db ipdb.IPdb, ip string) (map[string]string, error) {
	if db == nil {
		return nil, nil
	}

	record, err := db.Geo(ip)
	if err != nil || record == nil {
		return nil, err
	}

	res := make(map[string]string, 4)

	res["city"] = record.City
	res["province"] = record.Region
	res["country"] = record.Country
	res["isp"] = record.Isp

	return res, nil
}

func DateFormatHandle(t *time.Time, fmts string) (string, error) {
	if t == nil {
		return "", fmt.Errorf("nil time")
	}
	if timefmt, ok := dateFormatStr[fmts]; ok {
		return t.Format(timefmt), nil
	}
	return "", fmt.Errorf("format pattern %v no support", fmts)
}

func GroupHandle(value interface{}, start, end float64) bool {
	num := conv.ToFloat64(value)

	if num >= start && num <= end {
		return true
	}

	return false
}

func GroupInHandle(value interface{}, set []interface{}) bool {
	for _, val := range set {
		if reflect.DeepEqual(value, val) {
			return true
		}
	}

	return false
}

var (
	errDateNoMatch = errors.New("no match")

	tzLocCacheMu sync.RWMutex
	tzLocCache   = make(map[string]*time.Location, 32)
)

const maxTZLocCacheSize = 512

func loadLocationCached(tz string) (*time.Location, error) {
	if tz == "" {
		return time.Local, nil
	}
	if loc, ok := fixedTimezoneLocations[tz]; ok {
		return loc, nil
	}
	if tz[0] == '+' || tz[0] == '-' {
		return nil, fmt.Errorf("fail to parse timezone %s", tz)
	}
	if tz == "Local" {
		return time.Local, nil
	}

	tzLocCacheMu.RLock()
	loc, ok := tzLocCache[tz]
	tzLocCacheMu.RUnlock()
	if ok {
		return loc, nil
	}

	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, err
	}

	tzLocCacheMu.Lock()
	if len(tzLocCache) >= maxTZLocCacheSize {
		tzLocCache = make(map[string]*time.Location, 32)
	}
	tzLocCache[tz] = loc
	tzLocCacheMu.Unlock()
	return loc, nil
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isASCIILetter(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

func parse2Digits(s string, i int) (int, bool) {
	d0, d1 := s[i]-'0', s[i+1]-'0'
	if d0 > 9 || d1 > 9 {
		return 0, false
	}
	return int(d0)*10 + int(d1), true
}

func parse4Digits(s string, i int) (int, bool) {
	hi, ok1 := parse2Digits(s, i)
	lo, ok2 := parse2Digits(s, i+2)
	if !ok1 || !ok2 {
		return 0, false
	}
	return hi*100 + lo, true
}

func parse3Digits(s string, i int) (int, bool) {
	d0, d1, d2 := s[i]-'0', s[i+1]-'0', s[i+2]-'0'
	if d0 > 9 || d1 > 9 || d2 > 9 {
		return 0, false
	}
	return int(d0)*100 + int(d1)*10 + int(d2), true
}

func parse6Digits(s string, i int) (int, bool) {
	hi, ok1 := parse3Digits(s, i)
	lo, ok2 := parse3Digits(s, i+3)
	if !ok1 || !ok2 {
		return 0, false
	}
	return hi*1000 + lo, true
}

func parseUintDigits(s string) (uint64, bool) {
	var v uint64
	for i := 0; i < len(s); i++ {
		d := s[i] - '0'
		if d > 9 {
			return 0, false
		}
		v = v*10 + uint64(d)
	}
	return v, true
}

func parseMonth3(s string, i int) (time.Month, bool) {
	k := uint32(s[i]|0x20)<<16 | uint32(s[i+1]|0x20)<<8 | uint32(s[i+2]|0x20)
	switch k {
	case 'j'<<16 | 'a'<<8 | 'n':
		return time.January, true
	case 'f'<<16 | 'e'<<8 | 'b':
		return time.February, true
	case 'm'<<16 | 'a'<<8 | 'r':
		return time.March, true
	case 'a'<<16 | 'p'<<8 | 'r':
		return time.April, true
	case 'm'<<16 | 'a'<<8 | 'y':
		return time.May, true
	case 'j'<<16 | 'u'<<8 | 'n':
		return time.June, true
	case 'j'<<16 | 'u'<<8 | 'l':
		return time.July, true
	case 'a'<<16 | 'u'<<8 | 'g':
		return time.August, true
	case 's'<<16 | 'e'<<8 | 'p':
		return time.September, true
	case 'o'<<16 | 'c'<<8 | 't':
		return time.October, true
	case 'n'<<16 | 'o'<<8 | 'v':
		return time.November, true
	case 'd'<<16 | 'e'<<8 | 'c':
		return time.December, true
	default:
		return 0, false
	}
}

func isWeekday3(s string, i int) bool {
	k := uint32(s[i]|0x20)<<16 | uint32(s[i+1]|0x20)<<8 | uint32(s[i+2]|0x20)
	switch k {
	case 'm'<<16 | 'o'<<8 | 'n',
		't'<<16 | 'u'<<8 | 'e',
		'w'<<16 | 'e'<<8 | 'd',
		't'<<16 | 'h'<<8 | 'u',
		'f'<<16 | 'r'<<8 | 'i',
		's'<<16 | 'a'<<8 | 't',
		's'<<16 | 'u'<<8 | 'n':
		return true
	default:
		return false
	}
}

func parseTZOffset(s string, i int) (int64, bool) {
	sign := s[i]
	if sign != '+' && sign != '-' {
		return 0, false
	}
	tzH, ok1 := parse2Digits(s, i+1)
	tzM, ok2 := parse2Digits(s, i+3)
	if !ok1 || !ok2 || tzH > 23 || tzM > 59 {
		return 0, false
	}
	off := int64(tzH*3600 + tzM*60)
	if sign == '-' {
		off = -off
	}
	return off, true
}

func parseTZOffsetColon(s string, i int) (int64, bool) {
	sign := s[i]
	if (sign != '+' && sign != '-') || s[i+3] != ':' {
		return 0, false
	}
	tzH, ok1 := parse2Digits(s, i+1)
	tzM, ok2 := parse2Digits(s, i+4)
	if !ok1 || !ok2 || tzH > 23 || tzM > 59 {
		return 0, false
	}
	off := int64(tzH*3600 + tzM*60)
	if sign == '-' {
		off = -off
	}
	return off, true
}

func parseHMS(s string, i int) (hour, min, sec int, ok bool) {
	hour, ok = parse2Digits(s, i)
	if !ok || hour > 23 {
		return 0, 0, 0, false
	}
	min, ok = parse2Digits(s, i+3)
	if !ok || min > 59 {
		return 0, 0, 0, false
	}
	sec, ok = parse2Digits(s, i+6)
	if !ok || sec > 59 {
		return 0, 0, 0, false
	}
	return hour, min, sec, true
}

func parseFracNsec(s string, start int) (nsec, nextPos, digits int, ok bool) {
	pos := start
	n := len(s)
	scale := 100_000_000
	for pos < n && isASCIIDigit(s[pos]) {
		if scale == 0 {
			return 0, pos, pos - start, false
		}
		nsec += int(s[pos]-'0') * scale
		scale /= 10
		pos++
	}
	if pos == start {
		return 0, start, 0, false
	}
	return nsec, pos, pos - start, true
}

func validYMD(year, month, day int) bool {
	return year >= 1678 && year <= 2261 && month >= 1 && month <= 12 && day >= 1 && day <= daysInMonth(year, month)
}

func parseDateTimeTailInLoc(s string, year, month, day int, loc *time.Location) (int64, bool) {
	n := len(s)
	if n == 10 {
		return time.Date(year, time.Month(month), day, 0, 0, 0, 0, loc).UnixNano(), true
	}
	if n < 16 || s[10] != ' ' || s[13] != ':' {
		return 0, false
	}
	hour, ok := parse2Digits(s, 11)
	if !ok || hour > 23 {
		return 0, false
	}
	min, ok := parse2Digits(s, 14)
	if !ok || min > 59 {
		return 0, false
	}
	if n == 16 {
		return time.Date(year, time.Month(month), day, hour, min, 0, 0, loc).UnixNano(), true
	}
	if n < 19 || s[16] != ':' {
		return 0, false
	}
	sec, ok := parse2Digits(s, 17)
	if !ok || sec > 59 {
		return 0, false
	}
	pos := 19
	nsec := 0
	if pos < n {
		if s[pos] != '.' && s[pos] != ',' {
			return 0, false
		}
		var okF bool
		nsec, pos, _, okF = parseFracNsec(s, pos+1)
		if !okF {
			return 0, false
		}
	}
	if pos != n {
		return 0, false
	}
	return time.Date(year, time.Month(month), day, hour, min, sec, nsec, loc).UnixNano(), true
}

func daysInMonth(year, month int) int {
	switch month {
	case 2:
		if (year%4 == 0 && year%100 != 0) || year%400 == 0 {
			return 29
		}
		return 28
	case 4, 6, 9, 11:
		return 30
	default:
		return 31
	}
}

// parseFastISO8601 parses common ISO8601/RFC3339 and SQL timestamps without allocations:
// YYYY-MM-DD(T| )HH:MM:SS[(.|,)f{1,9}][Z|z|[ ](+|-)HH[:]MM].
func parseFastISO8601(s string, loc *time.Location) (int64, bool) {
	n := len(s)
	if n < 19 || s[4] != '-' || s[7] != '-' || (s[10] != 'T' && s[10] != ' ') || s[13] != ':' || s[16] != ':' {
		return 0, false
	}

	year, ok := parse4Digits(s, 0)
	if !ok || year < 1678 || year > 2261 {
		return 0, false
	}
	month, ok := parse2Digits(s, 5)
	if !ok || month < 1 || month > 12 {
		return 0, false
	}
	day, ok := parse2Digits(s, 8)
	if !ok || day < 1 || day > daysInMonth(year, month) {
		return 0, false
	}
	hour, ok := parse2Digits(s, 11)
	if !ok || hour > 23 {
		return 0, false
	}
	min, ok := parse2Digits(s, 14)
	if !ok || min > 59 {
		return 0, false
	}
	sec, ok := parse2Digits(s, 17)
	if !ok || sec > 59 {
		return 0, false
	}

	pos := 19
	nsec := 0
	if pos < n && (s[pos] == '.' || s[pos] == ',') {
		pos++
		start := pos
		scale := 100_000_000
		for pos < n && isASCIIDigit(s[pos]) {
			if scale == 0 {
				return 0, false
			}
			nsec += int(s[pos]-'0') * scale
			scale /= 10
			pos++
		}
		if pos == start {
			return 0, false
		}
	}

	if pos == n {
		if loc == nil {
			loc = time.Local
		}
		return time.Date(year, time.Month(month), day, hour, min, sec, nsec, loc).UnixNano(), true
	}

	rest := s[pos:]
	if len(rest) == 1 && (rest[0] == 'Z' || rest[0] == 'z') {
		return time.Date(year, time.Month(month), day, hour, min, sec, nsec, time.UTC).UnixNano(), true
	}

	if s[10] == ' ' && len(rest) >= 6 && rest[0] == ' ' {
		rest = rest[1:]
	}

	if len(rest) == 5 || len(rest) == 6 {
		sign := rest[0]
		if sign != '+' && sign != '-' {
			return 0, false
		}
		tzH, ok1 := parse2Digits(rest, 1)
		if !ok1 || tzH > 23 {
			return 0, false
		}
		var tzM int
		var ok2 bool
		if len(rest) == 6 {
			if rest[3] != ':' {
				return 0, false
			}
			tzM, ok2 = parse2Digits(rest, 4)
		} else {
			tzM, ok2 = parse2Digits(rest, 3)
		}
		if !ok2 || tzM > 59 {
			return 0, false
		}
		offsetSec := int64(tzH*3600 + tzM*60)
		if sign == '-' {
			offsetSec = -offsetSec
		}
		return time.Date(year, time.Month(month), day, hour, min, sec, nsec, time.UTC).UnixNano() - offsetSec*int64(time.Second), true
	}

	return 0, false
}

func parseDatePattern(value string, loc *time.Location) (int64, error) {
	if loc == nil {
		loc = time.Local
	}
	n := len(value)
	if n < 15 {
		return 0, errDateNoMatch
	}

	c0 := value[0]
	if isASCIILetter(c0) {
		// Pattern 5: apache, "Tue May 18 06:25:05.176170 2021"
		if n >= 30 && value[3] == ' ' && value[n-5] == ' ' && value[n-12] == '.' {
			if (n == 30 || n == 31) && value[7] == ' ' && value[n-15] == ':' && value[n-18] == ':' {
				if ts, ok := parseApacheErrorDateDirect(value, loc); ok {
					return ts, nil
				}
			}
			if tm, err := time.ParseInLocation("Mon Jan 2 15:04:05.000000 2006", value, loc); err == nil {
				return tm.UnixNano(), nil
			}
		}
		return 0, errDateNoMatch
	}

	if !isASCIIDigit(c0) {
		return 0, errDateNoMatch
	}

	// Pattern 0: nginx/apache HTTPDATE, "02/Jan/2006:15:04:05 -0700"
	if n >= 26 && value[2] == '/' && value[6] == '/' && value[11] == ':' && value[14] == ':' && value[17] == ':' && value[20] == ' ' {
		if n == 26 {
			if ts, ok := parseHTTPDateDirect(value); ok {
				return ts, nil
			}
		}
		if tm, err := time.ParseInLocation("02/Jan/2006:15:04:05 -0700", value, loc); err == nil {
			return tm.UnixNano(), nil
		}
	}

	// Pattern 1 & 2: redis, "14 May 2019 19:11:40.164" or "14 May 19:11:40.164"
	if value[2] == ' ' && isASCIIDigit(value[1]) && value[n-4] == '.' && value[n-7] == ':' && value[n-10] == ':' {
		if n >= 24 {
			if n == 24 && value[6] == ' ' && value[11] == ' ' {
				if ts, ok := parseRedisDateWithYearDirect(value, loc); ok {
					return ts, nil
				}
			}
			if tm, err := time.ParseInLocation("02 Jan 2006 15:04:05.000", value, loc); err == nil {
				return tm.UnixNano(), nil
			}
		}
		if n >= 19 {
			if n == 19 && value[6] == ' ' {
				if ts, ok := parseRedisDateNoYearDirect(value, loc); ok {
					return ts, nil
				}
			}
			var buf [48]byte
			b := append(buf[:0], value...)
			b = append(b, ' ')
			b = strconv.AppendInt(b, int64(time.Now().Year()), 10)
			if tm, err := time.ParseInLocation("02 Jan 15:04:05.000 2006", string(b), loc); err == nil {
				return tm.UnixNano(), nil
			}
		}
	}

	// Pattern 3: mysql, "171113 14:14:20"
	if value[6] == ' ' && value[n-3] == ':' && value[n-6] == ':' &&
		isASCIIDigit(value[1]) && isASCIIDigit(value[2]) && isASCIIDigit(value[3]) && isASCIIDigit(value[4]) && isASCIIDigit(value[5]) {
		if n == 15 {
			if ts, ok := parseMySQLDateDirect(value, loc); ok {
				return ts, nil
			}
		}
		if tm, err := time.ParseInLocation("060102 15:04:05", value, loc); err == nil {
			return tm.UnixNano(), nil
		}
	}

	// Pattern 4: gin, "2021/02/27 - 14:14:20"
	if n >= 21 && value[4] == '/' && value[7] == '/' && value[10] == ' ' && value[n-3] == ':' && value[n-6] == ':' {
		if n == 21 && value[11] == '-' && value[12] == ' ' {
			if ts, ok := parseGinDateDirect(value, loc); ok {
				return ts, nil
			}
		}
		if tm, err := time.ParseInLocation("2006/01/02 - 15:04:05", value, loc); err == nil {
			return tm.UnixNano(), nil
		}
	}

	// Pattern 6: postgresql, "2021-05-27 06:54:14.760 UTC"
	if n >= 27 && value[4] == '-' && value[7] == '-' && value[10] == ' ' && value[n-8] == '.' && value[n-4:] == " UTC" {
		if n == 27 && value[13] == ':' && value[16] == ':' {
			if ts, ok := parsePostgresUTCDateDirect(value, loc); ok {
				return ts, nil
			}
		}
		if tm, err := time.ParseInLocation("2006-01-02 15:04:05.000 UTC", value, loc); err == nil {
			return tm.UnixNano(), nil
		}
	}

	return 0, errDateNoMatch
}

func parseHTTPDateDirect(s string) (int64, bool) {
	day, ok := parse2Digits(s, 0)
	if !ok {
		return 0, false
	}
	month, ok := parseMonth3(s, 3)
	if !ok {
		return 0, false
	}
	year, ok := parse4Digits(s, 7)
	if !ok || !validYMD(year, int(month), day) {
		return 0, false
	}
	hour, min, sec, ok := parseHMS(s, 12)
	if !ok {
		return 0, false
	}
	offSec, ok := parseTZOffset(s, 21)
	if !ok {
		return 0, false
	}
	return time.Date(year, month, day, hour, min, sec, 0, time.UTC).UnixNano() - offSec*int64(time.Second), true
}

func parseHTTPDateNoTZDirect(s string, loc *time.Location) (int64, bool) {
	day, ok := parse2Digits(s, 0)
	if !ok {
		return 0, false
	}
	month, ok := parseMonth3(s, 3)
	if !ok {
		return 0, false
	}
	year, ok := parse4Digits(s, 7)
	if !ok || !validYMD(year, int(month), day) {
		return 0, false
	}
	hour, min, sec, ok := parseHMS(s, 12)
	if !ok {
		return 0, false
	}
	return time.Date(year, month, day, hour, min, sec, 0, loc).UnixNano(), true
}

func parseRedisDateWithYearDirect(s string, loc *time.Location) (int64, bool) {
	day, ok := parse2Digits(s, 0)
	if !ok {
		return 0, false
	}
	month, ok := parseMonth3(s, 3)
	if !ok {
		return 0, false
	}
	year, ok := parse4Digits(s, 7)
	if !ok || !validYMD(year, int(month), day) {
		return 0, false
	}
	hour, min, sec, ok := parseHMS(s, 12)
	if !ok {
		return 0, false
	}
	ms, ok := parse3Digits(s, 21)
	if !ok {
		return 0, false
	}
	return time.Date(year, month, day, hour, min, sec, ms*1_000_000, loc).UnixNano(), true
}

func parseRedisDateNoYearDirect(s string, loc *time.Location) (int64, bool) {
	day, ok := parse2Digits(s, 0)
	if !ok {
		return 0, false
	}
	month, ok := parseMonth3(s, 3)
	if !ok {
		return 0, false
	}
	year := time.Now().Year()
	if !validYMD(year, int(month), day) {
		return 0, false
	}
	hour, min, sec, ok := parseHMS(s, 7)
	if !ok {
		return 0, false
	}
	ms, ok := parse3Digits(s, 16)
	if !ok {
		return 0, false
	}
	return time.Date(year, month, day, hour, min, sec, ms*1_000_000, loc).UnixNano(), true
}

func parseMySQLDateDirect(s string, loc *time.Location) (int64, bool) {
	yy, ok := parse2Digits(s, 0)
	if !ok {
		return 0, false
	}
	year := 2000 + yy
	if yy >= 69 {
		year = 1900 + yy
	}
	month, ok := parse2Digits(s, 2)
	if !ok {
		return 0, false
	}
	day, ok := parse2Digits(s, 4)
	if !ok || !validYMD(year, month, day) {
		return 0, false
	}
	hour, min, sec, ok := parseHMS(s, 7)
	if !ok {
		return 0, false
	}
	return time.Date(year, time.Month(month), day, hour, min, sec, 0, loc).UnixNano(), true
}

func parseGinDateDirect(s string, loc *time.Location) (int64, bool) {
	year, ok := parse4Digits(s, 0)
	if !ok {
		return 0, false
	}
	month, ok := parse2Digits(s, 5)
	if !ok {
		return 0, false
	}
	day, ok := parse2Digits(s, 8)
	if !ok || !validYMD(year, month, day) {
		return 0, false
	}
	hour, min, sec, ok := parseHMS(s, 13)
	if !ok {
		return 0, false
	}
	return time.Date(year, time.Month(month), day, hour, min, sec, 0, loc).UnixNano(), true
}

func parsePostgresUTCDateDirect(s string, loc *time.Location) (int64, bool) {
	year, ok := parse4Digits(s, 0)
	if !ok {
		return 0, false
	}
	month, ok := parse2Digits(s, 5)
	if !ok {
		return 0, false
	}
	day, ok := parse2Digits(s, 8)
	if !ok || !validYMD(year, month, day) {
		return 0, false
	}
	hour, min, sec, ok := parseHMS(s, 11)
	if !ok {
		return 0, false
	}
	ms, ok := parse3Digits(s, 20)
	if !ok {
		return 0, false
	}
	return time.Date(year, time.Month(month), day, hour, min, sec, ms*1_000_000, loc).UnixNano(), true
}

func parseApacheErrorDateDirect(s string, loc *time.Location) (int64, bool) {
	if !isWeekday3(s, 0) {
		return 0, false
	}
	month, ok := parseMonth3(s, 4)
	if !ok {
		return 0, false
	}
	var day, timeIdx int
	if len(s) == 30 {
		if !isASCIIDigit(s[8]) || s[9] != ' ' {
			return 0, false
		}
		day = int(s[8] - '0')
		timeIdx = 10
	} else {
		if s[10] != ' ' {
			return 0, false
		}
		if s[8] == ' ' {
			if !isASCIIDigit(s[9]) {
				return 0, false
			}
			day = int(s[9] - '0')
		} else {
			day, ok = parse2Digits(s, 8)
			if !ok {
				return 0, false
			}
		}
		timeIdx = 11
	}
	year, ok := parse4Digits(s, len(s)-4)
	if !ok || !validYMD(year, int(month), day) {
		return 0, false
	}
	hour, min, sec, ok := parseHMS(s, timeIdx)
	if !ok {
		return 0, false
	}
	usec, ok := parse6Digits(s, timeIdx+9)
	if !ok {
		return 0, false
	}
	return time.Date(year, month, day, hour, min, sec, usec*1000, loc).UnixNano(), true
}

// parseDateDirect performs deterministic length + byte/separator signature
// dispatch across ISO8601/SQL, Go time.String(), Nginx/Apache/Redis/MySQL/Gin/
// PostgreSQL, RFC1123Z, RubyDate, ANSIC, slash/colon/dot, and numeric epoch
// formats in exact priority order with zero heap allocations.
func parseDateDirect(value string, loc *time.Location) (int64, bool) {
	if loc == nil {
		loc = time.Local
	}
	n := len(value)
	if n < 4 {
		return 0, false
	}

	c0 := value[0]
	if isASCIIDigit(c0) {
		// 1. ISO8601 / SQL / PostgreSQL / Go time.String() (s[4] == '-')
		if n >= 7 && value[4] == '-' {
			if n >= 19 && value[7] == '-' && (value[10] == 'T' || value[10] == ' ') && value[13] == ':' && value[16] == ':' {
				if ts, ok := parseISO8601Extended(value, loc); ok {
					return ts, true
				}
				return 0, false
			}
			if n == 16 && value[7] == '-' && (value[10] == ' ' || value[10] == 'T') && value[13] == ':' {
				year, ok1 := parse4Digits(value, 0)
				month, ok2 := parse2Digits(value, 5)
				day, ok3 := parse2Digits(value, 8)
				hour, ok4 := parse2Digits(value, 11)
				min, ok5 := parse2Digits(value, 14)
				if ok1 && ok2 && ok3 && ok4 && ok5 && validYMD(year, month, day) && hour <= 23 && min <= 59 {
					return time.Date(year, time.Month(month), day, hour, min, 0, 0, loc).UnixNano(), true
				}
				return 0, false
			}
			if n == 10 && value[7] == '-' {
				year, ok1 := parse4Digits(value, 0)
				month, ok2 := parse2Digits(value, 5)
				day, ok3 := parse2Digits(value, 8)
				if ok1 && ok2 && ok3 && validYMD(year, month, day) {
					return time.Date(year, time.Month(month), day, 0, 0, 0, 0, loc).UnixNano(), true
				}
				return 0, false
			}
			if n == 7 {
				year, ok1 := parse4Digits(value, 0)
				month, ok2 := parse2Digits(value, 5)
				if ok1 && ok2 && validYMD(year, month, 1) {
					return time.Date(year, time.Month(month), 1, 0, 0, 0, 0, loc).UnixNano(), true
				}
				return 0, false
			}
			return 0, false
		}

		// 2. Nginx/Apache HTTPDATE (02/Jan/2006:15:04:05 -0700) & US MM/DD/YYYY [...]
		if value[2] == '/' {
			if n == 26 && value[6] == '/' && value[11] == ':' && value[14] == ':' && value[17] == ':' && value[20] == ' ' {
				if ts, ok := parseHTTPDateDirect(value); ok {
					return ts, true
				}
				return 0, false
			}
			if n >= 10 && value[5] == '/' {
				month, ok1 := parse2Digits(value, 0)
				day, ok2 := parse2Digits(value, 3)
				year, ok3 := parse4Digits(value, 6)
				if ok1 && ok2 && ok3 && validYMD(year, month, day) {
					if ts, ok := parseDateTimeTailInLoc(value, year, month, day, loc); ok {
						return ts, true
					}
				}
			}
			return 0, false
		}

		// 3. Redis ("02 Jan 2006 15:04:05.000" / "02 Jan 15:04:05.000")
		if value[2] == ' ' && n >= 19 && value[6] == ' ' && value[n-4] == '.' && value[n-7] == ':' && value[n-10] == ':' {
			if n == 24 && value[11] == ' ' {
				if ts, ok := parseRedisDateWithYearDirect(value, loc); ok {
					return ts, true
				}
			} else if n == 19 {
				if ts, ok := parseRedisDateNoYearDirect(value, loc); ok {
					return ts, true
				}
			}
			return 0, false
		}

		// 4. Gin ("2006/01/02 - 15:04:05") & YYYY/MM/DD [HH:MM[:SS[.f]]]
		if n >= 10 && value[4] == '/' && value[7] == '/' {
			if n == 21 && value[10] == ' ' && value[11] == '-' && value[12] == ' ' && value[15] == ':' && value[18] == ':' {
				if ts, ok := parseGinDateDirect(value, loc); ok {
					return ts, true
				}
				return 0, false
			}
			year, ok1 := parse4Digits(value, 0)
			month, ok2 := parse2Digits(value, 5)
			day, ok3 := parse2Digits(value, 8)
			if ok1 && ok2 && ok3 && validYMD(year, month, day) {
				if ts, ok := parseDateTimeTailInLoc(value, year, month, day, loc); ok {
					return ts, true
				}
			}
			return 0, false
		}

		// 5. Colon date YYYY:MM:DD [HH:MM[:SS[.f]]]
		if n >= 10 && value[4] == ':' && value[7] == ':' {
			year, ok1 := parse4Digits(value, 0)
			month, ok2 := parse2Digits(value, 5)
			day, ok3 := parse2Digits(value, 8)
			if ok1 && ok2 && ok3 && validYMD(year, month, day) {
				if ts, ok := parseDateTimeTailInLoc(value, year, month, day, loc); ok {
					return ts, true
				}
			}
			return 0, false
		}

		// 6. Dot date YYYY.MM / YYYY.MM.DD
		if n >= 7 && value[4] == '.' {
			if n == 7 {
				year, ok1 := parse4Digits(value, 0)
				month, ok2 := parse2Digits(value, 5)
				if ok1 && ok2 && validYMD(year, month, 1) {
					return time.Date(year, time.Month(month), 1, 0, 0, 0, 0, loc).UnixNano(), true
				}
			} else if n == 10 && value[7] == '.' {
				year, ok1 := parse4Digits(value, 0)
				month, ok2 := parse2Digits(value, 5)
				day, ok3 := parse2Digits(value, 8)
				if ok1 && ok2 && ok3 && validYMD(year, month, day) {
					return time.Date(year, time.Month(month), day, 0, 0, 0, 0, loc).UnixNano(), true
				}
			}
			return 0, false
		}

		// 7. MySQL ("060102 15:04:05")
		if n == 15 && value[6] == ' ' && value[9] == ':' && value[12] == ':' {
			if ts, ok := parseMySQLDateDirect(value, loc); ok {
				return ts, true
			}
			return 0, false
		}

		// 8. Pure ASCII digit strings (Unix s/ms/us/ns & compact YYYY / YYYYMMDD / YYYYMMDDHHMMSS)
		switch n {
		case 19:
			if u, ok := parseUintDigits(value); ok && u <= math.MaxInt64 {
				return int64(u), true
			}
		case 16:
			if u, ok := parseUintDigits(value); ok && u <= math.MaxInt64/1000 {
				return int64(u) * 1000, true
			}
		case 14:
			year, ok1 := parse4Digits(value, 0)
			month, ok2 := parse2Digits(value, 4)
			day, ok3 := parse2Digits(value, 6)
			hour, ok4 := parse2Digits(value, 8)
			min, ok5 := parse2Digits(value, 10)
			sec, ok6 := parse2Digits(value, 12)
			if ok1 && ok2 && ok3 && ok4 && ok5 && ok6 && validYMD(year, month, day) && hour <= 23 && min <= 59 && sec <= 59 {
				return time.Date(year, time.Month(month), day, hour, min, sec, 0, loc).UnixNano(), true
			}
		case 13:
			if u, ok := parseUintDigits(value); ok && u <= math.MaxInt64/1_000_000 {
				return int64(u) * 1_000_000, true
			}
		case 10:
			if u, ok := parseUintDigits(value); ok && u <= 9223372036 {
				return int64(u) * 1_000_000_000, true
			}
		case 8:
			year, ok1 := parse4Digits(value, 0)
			month, ok2 := parse2Digits(value, 4)
			day, ok3 := parse2Digits(value, 6)
			if ok1 && ok2 && ok3 && validYMD(year, month, day) {
				return time.Date(year, time.Month(month), day, 0, 0, 0, 0, loc).UnixNano(), true
			}
		case 4:
			if year, ok := parse4Digits(value, 0); ok && year >= 1678 && year <= 2261 {
				return time.Date(year, time.January, 1, 0, 0, 0, 0, loc).UnixNano(), true
			}
		}
		return 0, false
	}

	if isASCIILetter(c0) {
		if value[3] == ' ' {
			// Apache error log: "Mon Jan 2 15:04:05.000000 2006"
			if (n == 30 || n == 31) && value[7] == ' ' && value[n-5] == ' ' && value[n-12] == '.' && value[n-15] == ':' && value[n-18] == ':' {
				if ts, ok := parseApacheErrorDateDirect(value, loc); ok {
					return ts, true
				}
				return 0, false
			}
			// RubyDate: "Mon Jan 02 15:04:05 -0700 2006"
			if n == 30 && value[7] == ' ' && value[10] == ' ' && value[13] == ':' && value[16] == ':' && value[19] == ' ' && value[25] == ' ' {
				if isWeekday3(value, 0) {
					if month, ok := parseMonth3(value, 4); ok {
						var day int
						var okD bool
						if value[8] == ' ' && isASCIIDigit(value[9]) {
							day, okD = int(value[9]-'0'), true
						} else {
							day, okD = parse2Digits(value, 8)
						}
						year, okY := parse4Digits(value, 26)
						hour, min, sec, okT := parseHMS(value, 11)
						offSec, okZ := parseTZOffset(value, 20)
						if okD && okY && okT && okZ && validYMD(year, int(month), day) {
							return time.Date(year, month, day, hour, min, sec, 0, time.UTC).UnixNano() - offSec*int64(time.Second), true
						}
					}
				}
				return 0, false
			}
			// ANSIC: "Mon Jan  2 15:04:05 2006" / "Mon Jan 02 15:04:05 2006"
			if n == 24 && value[7] == ' ' && value[10] == ' ' && value[13] == ':' && value[16] == ':' && value[19] == ' ' {
				if isWeekday3(value, 0) {
					if month, ok := parseMonth3(value, 4); ok {
						var day int
						var okD bool
						if value[8] == ' ' && isASCIIDigit(value[9]) {
							day, okD = int(value[9]-'0'), true
						} else {
							day, okD = parse2Digits(value, 8)
						}
						year, okY := parse4Digits(value, 20)
						hour, min, sec, okT := parseHMS(value, 11)
						if okD && okY && okT && validYMD(year, int(month), day) {
							return time.Date(year, month, day, hour, min, sec, 0, loc).UnixNano(), true
						}
					}
				}
				return 0, false
			}
			return 0, false
		}

		// RFC1123Z: "Mon, 02 Jan 2006 15:04:05 -0700" / "Mon, 2 Jan 2006 15:04:05 -0700"
		if value[3] == ',' && (n == 30 || n == 31) && value[4] == ' ' && isWeekday3(value, 0) {
			var day, moIdx int
			var okD bool
			if n == 31 && value[7] == ' ' {
				day, okD = parse2Digits(value, 5)
				moIdx = 8
			} else if n == 30 && value[6] == ' ' && isASCIIDigit(value[5]) {
				day, okD = int(value[5]-'0'), true
				moIdx = 7
			}
			if okD && value[moIdx+3] == ' ' && value[moIdx+8] == ' ' && value[moIdx+11] == ':' && value[moIdx+14] == ':' && value[moIdx+17] == ' ' {
				month, okM := parseMonth3(value, moIdx)
				year, okY := parse4Digits(value, moIdx+4)
				hour, min, sec, okT := parseHMS(value, moIdx+9)
				offSec, okZ := parseTZOffset(value, moIdx+18)
				if okM && okY && okT && okZ && validYMD(year, int(month), day) {
					return time.Date(year, month, day, hour, min, sec, 0, time.UTC).UnixNano() - offSec*int64(time.Second), true
				}
			}
		}
	}

	return 0, false
}

// parseISO8601Extended parses YYYY-MM-DD(T| )HH:MM:SS[(.|,)f{1,9}] with optional
// Z/z, numeric offset ±HH[:]MM, Go time.String() offset+zone[+monotonic], or
// PostgreSQL/SQL trailing " UTC"/" GMT"/" CST" in exact priority order.
func parseISO8601Extended(s string, loc *time.Location) (int64, bool) {
	n := len(s)
	year, ok := parse4Digits(s, 0)
	if !ok {
		return 0, false
	}
	month, ok := parse2Digits(s, 5)
	if !ok {
		return 0, false
	}
	day, ok := parse2Digits(s, 8)
	if !ok || !validYMD(year, month, day) {
		return 0, false
	}
	hour, min, sec, ok := parseHMS(s, 11)
	if !ok {
		return 0, false
	}

	pos := 19
	nsec := 0
	if pos < n && (s[pos] == '.' || s[pos] == ',') {
		var okF bool
		nsec, pos, _, okF = parseFracNsec(s, pos+1)
		if !okF {
			return 0, false
		}
	}

	if pos == n {
		return time.Date(year, time.Month(month), day, hour, min, sec, nsec, loc).UnixNano(), true
	}

	rest := s[pos:]
	if len(rest) == 1 && (rest[0] == 'Z' || rest[0] == 'z') {
		return time.Date(year, time.Month(month), day, hour, min, sec, nsec, time.UTC).UnixNano(), true
	}

	if s[10] == ' ' && rest[0] == ' ' {
		afterSp := rest[1:]
		if len(afterSp) == 5 {
			if offSec, ok := parseTZOffset(afterSp, 0); ok {
				return time.Date(year, time.Month(month), day, hour, min, sec, nsec, time.UTC).UnixNano() - offSec*int64(time.Second), true
			}
		} else if len(afterSp) == 6 {
			if offSec, ok := parseTZOffsetColon(afterSp, 0); ok {
				return time.Date(year, time.Month(month), day, hour, min, sec, nsec, time.UTC).UnixNano() - offSec*int64(time.Second), true
			}
		} else if len(afterSp) == 3 && (afterSp == "UTC" || afterSp == "GMT" || afterSp == "CST") {
			// Matches both parseDatePattern Pattern 6 ("2006-01-02 15:04:05.000 UTC")
			// and dateparse literal trailing zone behavior: interpreted in loc.
			return time.Date(year, time.Month(month), day, hour, min, sec, nsec, loc).UnixNano(), true
		} else if len(afterSp) >= 8 && (afterSp[0] == '+' || afterSp[0] == '-') && afterSp[5] == ' ' {
			if offSec, ok := parseTZOffset(afterSp, 0); ok {
				tail := afterSp[6:]
				if (len(tail) == 3 && isASCIILetter(tail[0]) && isASCIILetter(tail[1]) && isASCIILetter(tail[2])) ||
					(len(tail) > 6 && isASCIILetter(tail[0]) && isASCIILetter(tail[1]) && isASCIILetter(tail[2]) && tail[3] == ' ' && tail[4] == 'm' && tail[5] == '=') ||
					(len(tail) >= 3 && (tail[0] == '+' || tail[0] == '-') && isASCIIDigit(tail[1]) && isASCIIDigit(tail[2])) {
					return time.Date(year, time.Month(month), day, hour, min, sec, nsec, time.UTC).UnixNano() - offSec*int64(time.Second), true
				}
			}
		}
		return 0, false
	}

	if len(rest) == 5 {
		if offSec, ok := parseTZOffset(rest, 0); ok {
			return time.Date(year, time.Month(month), day, hour, min, sec, nsec, time.UTC).UnixNano() - offSec*int64(time.Second), true
		}
	} else if len(rest) == 6 {
		if offSec, ok := parseTZOffsetColon(rest, 0); ok {
			return time.Date(year, time.Month(month), day, hour, min, sec, nsec, time.UTC).UnixNano() - offSec*int64(time.Second), true
		}
	}

	return 0, false
}

func parseTimestampInLocation(value string, timezone *time.Location) (int64, error) {
	if unixTime, ok := parseDateDirect(value, timezone); ok {
		return unixTime, nil
	}

	// Fallback for out-of-range years in custom patterns or exotic dateparse layouts.
	if unixTime, err := parseDatePattern(value, timezone); err == nil {
		return unixTime, nil
	}

	t, err := dateparse.ParseIn(value, timezone)
	if err != nil {
		return 0, err
	}
	return t.UnixNano(), nil
}

func TimestampHandle(value, tz string) (int64, error) {
	timezone, err := loadLocationCached(tz)
	if err != nil {
		return 0, err
	}
	return parseTimestampInLocation(value, timezone)
}

// parseTimeWithLayout accelerates hot fixed Go time layouts used by
// default_time_with_fmt with zero allocations while falling back to
// time.ParseInLocation for all other layouts and edge cases.
func parseTimeWithLayout(layout, value string, loc *time.Location) (int64, error) {
	if loc == nil {
		loc = time.Local
	}
	n := len(value)
	switch layout {
	case time.RFC3339, time.RFC3339Nano:
		if n >= 20 && value[4] == '-' && value[7] == '-' && value[10] == 'T' && value[13] == ':' && value[16] == ':' {
			year, ok1 := parse4Digits(value, 0)
			month, ok2 := parse2Digits(value, 5)
			day, ok3 := parse2Digits(value, 8)
			hour, min, sec, ok4 := parseHMS(value, 11)
			if ok1 && ok2 && ok3 && ok4 && validYMD(year, month, day) {
				pos := 19
				nsec := 0
				okFrac := true
				if pos < n && (value[pos] == '.' || value[pos] == ',') {
					nsec, pos, _, okFrac = parseFracNsec(value, pos+1)
				}
				if okFrac {
					rest := value[pos:]
					if len(rest) == 1 && rest[0] == 'Z' {
						return time.Date(year, time.Month(month), day, hour, min, sec, nsec, time.UTC).UnixNano(), nil
					}
					if len(rest) == 6 {
						if offSec, okZ := parseTZOffsetColon(rest, 0); okZ {
							return time.Date(year, time.Month(month), day, hour, min, sec, nsec, time.UTC).UnixNano() - offSec*int64(time.Second), nil
						}
					}
				}
			}
		}
	case "2006-01-02 15:04:05":
		if n == 19 && value[4] == '-' && value[7] == '-' && value[10] == ' ' && value[13] == ':' && value[16] == ':' {
			year, ok1 := parse4Digits(value, 0)
			month, ok2 := parse2Digits(value, 5)
			day, ok3 := parse2Digits(value, 8)
			hour, min, sec, ok4 := parseHMS(value, 11)
			if ok1 && ok2 && ok3 && ok4 && validYMD(year, month, day) {
				return time.Date(year, time.Month(month), day, hour, min, sec, 0, loc).UnixNano(), nil
			}
		}
	case "2006-01-02T15:04:05":
		if n == 19 && value[4] == '-' && value[7] == '-' && value[10] == 'T' && value[13] == ':' && value[16] == ':' {
			year, ok1 := parse4Digits(value, 0)
			month, ok2 := parse2Digits(value, 5)
			day, ok3 := parse2Digits(value, 8)
			hour, min, sec, ok4 := parseHMS(value, 11)
			if ok1 && ok2 && ok3 && ok4 && validYMD(year, month, day) {
				return time.Date(year, time.Month(month), day, hour, min, sec, 0, loc).UnixNano(), nil
			}
		}
	case "2006-01-02 15:04:05.000":
		if n == 23 && value[4] == '-' && value[7] == '-' && value[10] == ' ' && value[13] == ':' && value[16] == ':' && value[19] == '.' {
			year, ok1 := parse4Digits(value, 0)
			month, ok2 := parse2Digits(value, 5)
			day, ok3 := parse2Digits(value, 8)
			hour, min, sec, ok4 := parseHMS(value, 11)
			ms, ok5 := parse3Digits(value, 20)
			if ok1 && ok2 && ok3 && ok4 && ok5 && validYMD(year, month, day) {
				return time.Date(year, time.Month(month), day, hour, min, sec, ms*1_000_000, loc).UnixNano(), nil
			}
		}
	case "2006-01-02T15:04:05.000000Z":
		// Literal 'Z' (not Z07:00) is parsed in loc by Go's time.ParseInLocation.
		if n == 27 && value[4] == '-' && value[7] == '-' && value[10] == 'T' && value[13] == ':' && value[16] == ':' && value[19] == '.' && value[26] == 'Z' {
			year, ok1 := parse4Digits(value, 0)
			month, ok2 := parse2Digits(value, 5)
			day, ok3 := parse2Digits(value, 8)
			hour, min, sec, ok4 := parseHMS(value, 11)
			usec, ok5 := parse6Digits(value, 20)
			if ok1 && ok2 && ok3 && ok4 && ok5 && validYMD(year, month, day) {
				return time.Date(year, time.Month(month), day, hour, min, sec, usec*1000, loc).UnixNano(), nil
			}
		}
	case "2006-01-02T15:04:05.000Z":
		if n == 24 && value[4] == '-' && value[7] == '-' && value[10] == 'T' && value[13] == ':' && value[16] == ':' && value[19] == '.' && value[23] == 'Z' {
			year, ok1 := parse4Digits(value, 0)
			month, ok2 := parse2Digits(value, 5)
			day, ok3 := parse2Digits(value, 8)
			hour, min, sec, ok4 := parseHMS(value, 11)
			ms, ok5 := parse3Digits(value, 20)
			if ok1 && ok2 && ok3 && ok4 && ok5 && validYMD(year, month, day) {
				return time.Date(year, time.Month(month), day, hour, min, sec, ms*1_000_000, loc).UnixNano(), nil
			}
		}
	case "02/Jan/2006:15:04:05 -0700":
		if n == 26 && value[2] == '/' && value[6] == '/' && value[11] == ':' && value[14] == ':' && value[17] == ':' && value[20] == ' ' {
			if ts, ok := parseHTTPDateDirect(value); ok {
				return ts, nil
			}
		}
	case "02/Jan/2006:15:04:05":
		if n == 20 && value[2] == '/' && value[6] == '/' && value[11] == ':' && value[14] == ':' && value[17] == ':' {
			if ts, ok := parseHTTPDateNoTZDirect(value, loc); ok {
				return ts, nil
			}
		}
	}

	t, err := time.ParseInLocation(layout, value, loc)
	if err != nil {
		return 0, err
	}
	return t.UnixNano(), nil
}

var dateFormatStr = map[string]string{
	"ANSIC":       time.ANSIC,
	"UnixDate":    time.UnixDate,
	"RubyDate":    time.RubyDate,
	"RFC822":      time.RFC822,
	"RFC822Z":     time.RFC822Z,
	"RFC850":      time.RFC850,
	"RFC1123":     time.RFC1123,
	"RFC1123Z":    time.RFC1123Z,
	"RFC3339":     time.RFC3339,
	"RFC3339Nano": time.RFC3339Nano,
	"Kitchen":     time.Kitchen,
	"Stamp":       time.Stamp,
	"StampMilli":  time.StampMilli,
	"StampMicro":  time.StampMicro,
	"StampNano":   time.StampNano,
}

func datetimeInnerFormat(fmt string) bool {
	if _, ok := dateFormatStr[fmt]; ok {
		return ok
	}
	return false
}

func JSONParse(jsonStr string) map[string]interface{} {
	res := make(map[string]interface{})
	if len(jsonStr) > maxJSONInputBytes || !checkJSONDepth(jsonStr, maxJSONNestingDepth) {
		return res
	}
	jsonObj := gjson.Parse(jsonStr)

	if isObject(jsonObj) {
		parseJSON2Map(jsonObj, res, "", 0)
	} else if isArray(jsonObj) {
		for idx, obj := range jsonObj.Array() {
			key := fmt.Sprintf("[%d]", idx)
			parseJSON2Map(obj, res, key, 1)
		}
	}

	return res
}

func parseJSON2Map(obj gjson.Result, res map[string]interface{}, prefix string, depth int) {
	if depth > maxJSONNestingDepth {
		return
	}
	if isObject(obj) {
		for key, value := range obj.Map() {
			if prefix != "" {
				key = prefix + "." + key
			}

			switch {
			case isObject(value):
				parseJSON2Map(value, res, key, depth+1)
			case isArray(value):
				for idx, v := range value.Array() {
					fullkey := key + "[" + fmt.Sprintf("%d", idx) + "]"
					parseJSON2Map(v, res, fullkey, depth+1)
				}
			default:
				res[key] = value.Value()
				continue
			}
		}
	} else {
		res[prefix] = obj.Value()
	}
}

func isObject(obj gjson.Result) bool {
	return obj.IsObject()
}

func isArray(obj gjson.Result) bool {
	return obj.IsArray()
}

var monthMaps = map[string]time.Month{
	"january":   time.January,
	"february":  time.February,
	"march":     time.March,
	"april":     time.April,
	"june":      time.June,
	"july":      time.July,
	"august":    time.August,
	"september": time.September,
	"october":   time.October,
	"november":  time.November,
	"december":  time.December,

	"jan": time.January,
	"feb": time.February,
	"mar": time.March,
	"apr": time.April,
	"may": time.May,
	"jun": time.June,
	"jul": time.July,
	"aug": time.August,
	"sep": time.September,
	"oct": time.October,
	"nov": time.November,
	"dec": time.December,
}

var fixedTimezoneLocations = map[string]*time.Location{
	"-12":    time.FixedZone("UTC-12", -12*3600),
	"-11":    time.FixedZone("UTC-11", -11*3600),
	"-10":    time.FixedZone("UTC-10", -10*3600),
	"-9:30":  time.FixedZone("UTC-9:30", -(9*3600 + 30*60)),
	"-9":     time.FixedZone("UTC-9", -9*3600),
	"-8":     time.FixedZone("UTC-8", -8*3600),
	"-7":     time.FixedZone("UTC-7", -7*3600),
	"-6":     time.FixedZone("UTC-6", -6*3600),
	"-5":     time.FixedZone("UTC-5", -5*3600),
	"-4":     time.FixedZone("UTC-4", -4*3600),
	"-3:30":  time.FixedZone("UTC-3:30", -(3*3600 + 30*60)),
	"-3":     time.FixedZone("UTC-3", -3*3600),
	"-2":     time.FixedZone("UTC-2", -2*3600),
	"-1":     time.FixedZone("UTC-1", -1*3600),
	"-0":     time.UTC,
	"+0":     time.UTC,
	"+1":     time.FixedZone("UTC+1", 1*3600),
	"+2":     time.FixedZone("UTC+2", 2*3600),
	"+3":     time.FixedZone("UTC+3", 3*3600),
	"+3:30":  time.FixedZone("UTC+3:30", 3*3600+30*60),
	"+4":     time.FixedZone("UTC+4", 4*3600),
	"+4:30":  time.FixedZone("UTC+4:30", 4*3600+30*60),
	"+5":     time.FixedZone("UTC+5", 5*3600),
	"+5:30":  time.FixedZone("UTC+5:30", 5*3600+30*60),
	"+5:45":  time.FixedZone("UTC+5:45", 5*3600+45*60),
	"+6":     time.FixedZone("UTC+6", 6*3600),
	"+6:30":  time.FixedZone("UTC+6:30", 6*3600+30*60),
	"+7":     time.FixedZone("UTC+7", 7*3600),
	"+8":     time.FixedZone("CST", 8*3600),
	"+8:45":  time.FixedZone("UTC+8:45", 8*3600+45*60),
	"+9":     time.FixedZone("UTC+9", 9*3600),
	"+9:30":  time.FixedZone("UTC+9:30", 9*3600+30*60),
	"+10":    time.FixedZone("UTC+10", 10*3600),
	"+10:30": time.FixedZone("UTC+10:30", 10*3600+30*60),
	"+11":    time.FixedZone("UTC+11", 11*3600),
	"+12":    time.FixedZone("UTC+12", 12*3600),
	"+12:45": time.FixedZone("UTC+12:45", 12*3600+45*60),
	"+13":    time.FixedZone("UTC+13", 13*3600),
	"+14":    time.FixedZone("UTC+14", 14*3600),

	"CST": time.FixedZone("CST", 8*3600),
	"UTC": time.UTC,
}
