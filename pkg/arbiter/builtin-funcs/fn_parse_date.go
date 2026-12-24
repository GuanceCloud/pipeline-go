// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"
	"regexp"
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

func TimestampHandle(value, tz string) (int64, error) {
	timezone := time.Local

	switch tz {
	case "":
	case "UTC":
		timezone = time.UTC
	case "CST":
		timezone = time.FixedZone("CST", 8*60*60)
	default:
		if tz[0] == '+' || tz[0] == '-' {
			minutes, ok := offsetMinutes[tz]
			if !ok {
				return 0, fmt.Errorf("fail to parse timezone %s", tz)
			}
			timezone = time.FixedZone(tz, minutes*60)
		} else {
			loc, err := time.LoadLocation(tz)
			if err != nil {
				return 0, err
			}
			timezone = loc
		}
	}

	if unixTime, err := parseDatePattern(value, timezone); err == nil {
		return unixTime, nil
	}

	t, err := dateparse.ParseIn(value, timezone)
	if err != nil {
		return 0, err
	}
	return t.UnixNano(), nil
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

var offsetMinutes = map[string]int{
	"-11":    -660,
	"-10":    -600,
	"-9:30":  -570,
	"-9":     -540,
	"-8":     -480,
	"-7":     -420,
	"-6":     -360,
	"-5":     -300,
	"-4":     -240,
	"-3:30":  -210,
	"-3":     -180,
	"-2":     -120,
	"-1":     -60,
	"+0":     0,
	"+1":     60,
	"+2":     120,
	"+3":     180,
	"+3:30":  210,
	"+4":     240,
	"+4:30":  270,
	"+5":     300,
	"+5:30":  330,
	"+5:45":  345,
	"+6":     360,
	"+6:30":  390,
	"+7":     420,
	"+8":     480,
	"+8:45":  525,
	"+9":     540,
	"+9:30":  570,
	"+10":    600,
	"+10:30": 630,
	"+11":    660,
	"+12":    720,
	"+12:45": 765,
	"+13":    780,
	"+14":    840,
}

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
		if c, err := regexp.Compile(p.pattern); err == nil {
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
