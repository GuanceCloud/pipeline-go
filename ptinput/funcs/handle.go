// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"strconv"
	"strings"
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

	ua := parseUserAgentBounded(str)

	res["isMobile"] = ua.Mobile()
	retType["isMobile"] = ast.Bool

	res["isBot"] = ua.Bot()
	retType["isBot"] = ast.Bool

	res["os"] = ua.OS()
	retType["os"] = ast.String

	name, version := ua.Browser()
	res["browser"] = name
	retType["browser"] = ast.String

	res["browserVer"] = version
	retType["browserVer"] = ast.String

	en, v := ua.Engine()
	res["engine"] = en
	retType["engine"] = ast.String
	res["engineVer"] = v
	retType["engineVer"] = ast.String
	res["ua"] = ua.Platform()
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
	n := len(value)
	if n < 15 {
		return 0, errDateNoMatch
	}

	c0 := value[0]
	if isASCIILetter(c0) {
		// Pattern 5: apache, "Tue May 18 06:25:05.176170 2021"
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

	// Pattern 0: nginx, "02/Jan/2006:15:04:05 -0700"
	if n >= 26 && value[2] == '/' && value[6] == '/' && value[11] == ':' && value[14] == ':' && value[17] == ':' && value[20] == ' ' {
		if tm, err := time.ParseInLocation("02/Jan/2006:15:04:05 -0700", value, loc); err == nil {
			return tm.UnixNano(), nil
		}
	}

	// Pattern 1 & 2: redis, "14 May 2019 19:11:40.164" or "14 May 19:11:40.164"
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

	// Pattern 3: mysql, "171113 14:14:20"
	if value[6] == ' ' && value[n-3] == ':' && value[n-6] == ':' &&
		isASCIIDigit(value[1]) && isASCIIDigit(value[2]) && isASCIIDigit(value[3]) && isASCIIDigit(value[4]) && isASCIIDigit(value[5]) {
		if tm, err := time.ParseInLocation("060102 15:04:05", value, loc); err == nil {
			return tm.UnixNano(), nil
		}
	}

	// Pattern 4: gin, "2021/02/27 - 14:14:20"
	if n >= 21 && value[4] == '/' && value[7] == '/' && value[10] == ' ' && value[n-3] == ':' && value[n-6] == ':' {
		if tm, err := time.ParseInLocation("2006/01/02 - 15:04:05", value, loc); err == nil {
			return tm.UnixNano(), nil
		}
	}

	// Pattern 6: postgresql, "2021-05-27 06:54:14.760 UTC"
	if n >= 27 && value[4] == '-' && value[7] == '-' && value[10] == ' ' && value[n-8] == '.' && strings.HasSuffix(value, " UTC") {
		if tm, err := time.ParseInLocation("2006-01-02 15:04:05.000 UTC", value, loc); err == nil {
			return tm.UnixNano(), nil
		}
	}

	return 0, errDateNoMatch
}

func TimestampHandle(value, tz string) (int64, error) {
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
