// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/araddon/dateparse"
)

var FnParseDateDesc = runtimev2.FnDesc{
	Name: "parse_date",
	Desc: "Parses a date string to a nanoseconds timestamp, support multiple date formats. " +
		"If the date string not include timezone and no timezone is provided, the local timezone is used.",
	Params: []*runtimev2.Param{
		{
			Name: "date",
			Desc: "The key to use for parsing.",
			Typs: []ast.DType{ast.String},
		},
		{
			Name: "timezone",
			Desc: "The timezone to use for parsing. If ",
			Typs: []ast.DType{ast.String},
			Val:  func() any { return "" },
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "The parsed timestamp in nanoseconds.",
			Typs: []ast.DType{ast.Int},
		},
		{
			Desc: "Whether the parsing was successful.",
			Typs: []ast.DType{ast.Bool},
		},
	},
}

func FnParseDateCheck(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, funcExpr, FnParseDateDesc.Params)
}

func FnParseDate(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	value, err := runtimev2.GetParamString(ctx, funcExpr, FnParseDateDesc.Params, 0)
	if err != nil {
		return err
	}

	tz, err := runtimev2.GetParamString(ctx, funcExpr, FnParseDateDesc.Params, 1)
	if err != nil {
		return err
	}

	if nanots, err := TimestampHandle(value, tz); err != nil {
		ctx.Regs.ReturnAppend(
			runtimev2.V{V: int64(0), T: ast.Int},
			runtimev2.V{V: false, T: ast.Bool},
		)
	} else {
		ctx.Regs.ReturnAppend(
			runtimev2.V{V: nanots, T: ast.Int},
			runtimev2.V{V: true, T: ast.Bool},
		)
	}
	return nil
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

const maxParseDateInputBytes = 1024

func TimestampHandle(value, tz string) (int64, error) {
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

	// pattern match first
	unixTime, err := parseDatePattern(value, timezone)

	if err == nil {
		return unixTime, nil
	}

	t, err := dateparse.ParseIn(value, timezone)
	if err != nil {
		return 0, err
	}

	// l.Debugf("parse `%s' -> %v(nano: %d)", value, t, t.UnixNano())

	return t.UnixNano(), nil
}

func parseDatePattern(value string, loc *time.Location) (int64, error) {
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
