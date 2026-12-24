// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"
	"net/url"
	"reflect"
	"regexp"
	"time"

	"github.com/GuanceCloud/pipeline-go/ptinput/ipdb"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/araddon/dateparse"
	"github.com/mssola/user_agent"
	conv "github.com/spf13/cast"
	"github.com/tidwall/gjson"
)

var datePattern = func() []struct {
	desc        string
	pattern     *regexp.Regexp
	goFmt       string
	defaultYear bool
} {
	dataPatternSource := []struct {
		desc        string
		pattern     string
		goFmt       string
		defaultYear bool
	}{
		{
			desc:    "nginx log datetime, 02/Jan/2006:15:04:05 -0700",
			pattern: `\d{2}/\w+/\d{4}:\d{2}:\d{2}:\d{2} \+\d{4}`,
			goFmt:   "02/Jan/2006:15:04:05 -0700",
		},
		{
			desc:    "redis log datetime, 14 May 2019 19:11:40.164",
			pattern: `\d{2} \w+ \d{4} \d{2}:\d{2}:\d{2}.\d{3}`,
			goFmt:   "02 Jan 2006 15:04:05.000",
		},
		{
			desc:        "redis log datetime, 14 May 19:11:40.164",
			pattern:     `\d{2} \w+ \d{2}:\d{2}:\d{2}.\d{3}`,
			goFmt:       "02 Jan 15:04:05.000 2006",
			defaultYear: true,
		},
		{
			desc:    "mysql, 171113 14:14:20",
			pattern: `\d{6} \d{2}:\d{2}:\d{2}`,
			goFmt:   "060102 15:04:05",
		},

		{
			desc:    "gin, 2021/02/27 - 14:14:20",
			pattern: `\d{4}/\d{2}/\d{2} - \d{2}:\d{2}:\d{2}`,
			goFmt:   "2006/01/02 - 15:04:05",
		},
		{
			desc:    "apache,  Tue May 18 06:25:05.176170 2021",
			pattern: `\w+ \w+ \d{2} \d{2}:\d{2}:\d{2}.\d{6} \d{4}`,
			goFmt:   "Mon Jan 2 15:04:05.000000 2006",
		},
		{
			desc:    "postgresql, 2021-05-27 06:54:14.760 UTC",
			pattern: `\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}\.\d{3} UTC`,
			goFmt:   "2006-01-02 15:04:05.000 UTC",
		},
	}

	dst := []struct {
		desc        string
		pattern     *regexp.Regexp
		goFmt       string
		defaultYear bool
	}{}

	for _, p := range dataPatternSource {
		if c, err := regexp.Compile(p.pattern); err != nil {
			l.Errorf("Compile `%s` failed!", p.goFmt)
		} else {
			dst = append(dst, struct {
				desc        string
				pattern     *regexp.Regexp
				goFmt       string
				defaultYear bool
			}{
				desc:        p.desc,
				pattern:     c,
				goFmt:       p.goFmt,
				defaultYear: p.defaultYear,
			})
		}
	}
	return dst
}()

func UrldecodeHandle(path string) (string, error) {
	params, err := url.QueryUnescape(path)
	if err != nil {
		return "", err
	}

	return params, nil
}

func UserAgentHandle(str string) (map[string]interface{}, map[string]ast.DType) {
	res := make(map[string]interface{})
	retType := make(map[string]ast.DType)

	ua := user_agent.New(str)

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
	if err != nil {
		return nil, err
	}

	res := make(map[string]string)

	res["city"] = record.City
	res["province"] = record.Region
	res["country"] = record.Country
	res["isp"] = record.Isp

	return res, nil
}

func DateFormatHandle(t *time.Time, fmts string) (string, error) {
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

func parseDatePattern(value string, loc *time.Location) (int64, error) {
	valueCpy := value
	for _, p := range datePattern {
		if p.defaultYear {
			ty := time.Now()
			year := ty.Year()
			value = fmt.Sprintf("%s %d", value, year)
		} else {
			value = valueCpy
		}

		// 默认定义的规则能匹配，不匹配的则由 dataparse 处理
		if tm, err := time.ParseInLocation(p.goFmt, value, loc); err != nil {
			continue
		} else {
			unixTime := tm.UnixNano()
			return unixTime, nil
		}
	}
	return 0, fmt.Errorf("no match")
}

func TimestampHandle(value, tz string) (int64, error) {
	var t time.Time
	var err error
	timezone := time.Local

	if tz != "" {
		// parse timezone as +x or -x using fixed offsets (never DST-observing cities)
		if tz[0] == '+' || tz[0] == '-' {
			loc, has := fixedTimezoneLocations[tz]
			if !has {
				return 0, fmt.Errorf("fail to parse timezone %s", tz)
			}
			timezone = loc
		} else if loc, has := fixedTimezoneLocations[tz]; has {
			timezone = loc
		} else if timezone, err = time.LoadLocation(tz); err != nil {
			return 0, err
		}
	}

	// pattern match first
	unixTime, err := parseDatePattern(value, timezone)

	if unixTime > 0 && err == nil {
		return unixTime, nil
	}

	if t, err = dateparse.ParseIn(value, timezone); err != nil {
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
	jsonObj := gjson.Parse(jsonStr)

	if isObject(jsonObj) {
		parseJSON2Map(jsonObj, res, "")
	} else if isArray(jsonObj) {
		for idx, obj := range jsonObj.Array() {
			key := fmt.Sprintf("[%d]", idx)
			parseJSON2Map(obj, res, key)
		}
	}

	return res
}

func parseJSON2Map(obj gjson.Result, res map[string]interface{}, prefix string) {
	if isObject(obj) {
		for key, value := range obj.Map() {
			if prefix != "" {
				key = prefix + "." + key
			}

			switch {
			case isObject(value):
				parseJSON2Map(value, res, key)
			case isArray(value):
				for idx, v := range value.Array() {
					fullkey := key + "[" + fmt.Sprintf("%d", idx) + "]"
					parseJSON2Map(v, res, fullkey)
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

	"UTC": time.UTC,
}

var timezoneList = map[string]string{
	"CST": "Asia/Shanghai",
	"UTC": "UTC",
}
