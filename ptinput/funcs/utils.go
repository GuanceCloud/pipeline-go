// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/platypus/pkg/ast"
	conv "github.com/spf13/cast"
)

func getKeyName(node *ast.Node) (string, error) {
	if node == nil {
		return "", fmt.Errorf("expect StringLiteral or Identifier or AttrExpr, got nil")
	}

	var key string

	switch node.NodeType { //nolint:exhaustive
	case ast.TypeIdentifier:
		key = node.Identifier().Name
	case ast.TypeAttrExpr:
		key = node.AttrExpr().String()
	case ast.TypeStringLiteral:
		key = node.StringLiteral().Val
	default:
		return "", fmt.Errorf("expect StringLiteral or Identifier or AttrExpr, got %s",
			node.NodeType)
	}
	return key, nil
}

func isPlVarbOrFunc(node *ast.Node) bool {
	if node == nil {
		return false
	}
	switch node.NodeType { //nolint:exhaustive
	case ast.TypeIdentifier, ast.TypeAttrExpr, ast.TypeCallExpr:
		return true
	default:
		return false
	}
}

const (
	InvalidInt   = math.MinInt32
	DefaultInt   = int64(0xdeadbeef)
	DefaultStr   = ""
	InvalidStr   = "deadbeaf"
	InvalidFloat = math.SmallestNonzeroFloat64
	DefaultFloat = float64(0.0)
)

func fixYear(now time.Time, x int64) (int, error) {
	if x == DefaultInt {
		return now.Year(), nil
	}

	if x < 0 {
		return -1, fmt.Errorf("year should larger than 0")
	}

	// year like 02 -> 2002, 21 -> 2021
	if x < int64(100) { //nolint:gomnd
		x += int64(now.Year() / 100 * 100) //nolint:gomnd
		return int(x), nil
	}

	return int(x), nil
}

func fixMonth(now time.Time, x string) (time.Month, error) {
	if x == DefaultStr {
		return now.Month(), nil
	}
	if len(x) == 1 && isASCIIDigit(x[0]) {
		v := int(x[0] - '0')
		if v < 1 || v > 12 {
			return time.Month(-1), fmt.Errorf("month should between [1,12], got %x,", x)
		}
		return time.Month(v), nil
	}
	if len(x) == 2 {
		if v, ok := parse2Digits(x, 0); ok {
			if v < 1 || v > 12 {
				return time.Month(-1), fmt.Errorf("month should between [1,12], got %x,", x)
			}
			return time.Month(v), nil
		}
	}
	if len(x) == 3 {
		if m, ok := parseMonth3(x, 0); ok {
			return m, nil
		}
	}
	if v, err := strconv.ParseInt(x, 10, 64); err == nil { // digital month: i.e., 01, 11
		if v < 1 || v > 12 {
			return time.Month(-1), fmt.Errorf("month should between [1,12], got %x,", x)
		}
		return time.Month(v), nil
	}
	// month like aug/august, january/jan
	v, ok := monthMaps[strings.ToLower(x)]
	if !ok {
		return InvalidInt, fmt.Errorf("unknown month %s", x)
	}
	return v, nil
}

func fixDay(now time.Time, x int64) (int, error) {
	if x == DefaultInt {
		return now.Day(), nil
	}

	if x < 1 || x > 31 {
		return -1, fmt.Errorf("month day should between [1,31], got %d", x)
	}

	return int(x), nil
}

func fixHour(now time.Time, x int64) (int, error) {
	if x == DefaultInt {
		return now.Hour(), nil
	}

	if x < 0 || x > 23 {
		return -1, fmt.Errorf("hour should between [0,24], got %d", x)
	}

	return int(x), nil
}

func fixMinute(now time.Time, x int64) (int, error) {
	if x == DefaultInt {
		return now.Minute(), nil
	}

	if x < 0 || x > 59 {
		return -1, fmt.Errorf("minute should between [0,59], got %d", x)
	}

	return int(x), nil
}

func fixSecond(x int64) (int, error) {
	if x == DefaultInt {
		return 0, nil
	}

	if x < 0 || x > 59 {
		return -1, fmt.Errorf("second should between [0,59], got %d", x)
	}

	return int(x), nil
}

func tz(s string) (*time.Location, error) {
	if s == "" {
		return time.UTC, nil
	}
	loc, err := loadLocationCached(s)
	if err != nil {
		return nil, fmt.Errorf("unknown timezone %s", s)
	}
	return loc, nil
}

func doCast(result interface{}, tInfo string) (interface{}, ast.DType) {
	switch strings.ToLower(tInfo) {
	case "bool":
		return conv.ToBool(result), ast.Bool

	case "int":
		return castToInt64(result), ast.Int

	case "float":
		return conv.ToFloat64(result), ast.Float

	case "str", "string":
		return conv.ToString(result), ast.String
	}

	return nil, ast.Nil
}

func castToInt64(result interface{}) int64 {
	switch v := result.(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case int32:
		return int64(v)
	case int16:
		return int64(v)
	case int8:
		return int64(v)
	case uint64:
		return int64(v)
	case uint:
		return int64(v)
	case uint32:
		return int64(v)
	case uint16:
		return int64(v)
	case uint8:
		return int64(v)
	case string:
		if i, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			return i
		}
		return conv.ToInt64(conv.ToFloat64(v))
	default:
		return conv.ToInt64(conv.ToFloat64(result))
	}
}

func getPoint(in any) (ptinput.PlInputPt, error) {
	if in == nil {
		return nil, fmt.Errorf("nil ptr: input")
	}

	pt, ok := in.(ptinput.PlInputPt)

	if !ok {
		return nil, fmt.Errorf("typeof input is not Point")
	}

	if pt == nil {
		return nil, fmt.Errorf("nil ptr: input")
	}
	return pt, nil
}

func getPtKey(in any, key string) (any, ast.DType, error) {
	pt, err := getPoint(in)
	if err != nil {
		return nil, ast.Invalid, err
	}

	if key == "_" {
		key = ptinput.Originkey
	}
	return pt.Get(key)
}

func getPtKeyRaw(in any, key string) (any, ast.DType, error) {
	pt, err := getPoint(in)
	if err != nil {
		return nil, ast.Invalid, err
	}

	if key == "_" {
		key = ptinput.Originkey
	}
	return pt.GetRaw(key)
}

func deletePtKey(in any, key string) {
	pt, err := getPoint(in)
	if err != nil {
		return
	}

	if key == "_" {
		key = ptinput.Originkey
	}

	pt.Delete(key)
}

func pointTime(in any) int64 {
	pt, ok := in.(ptinput.PlInputPt)
	if !ok {
		return time.Now().UnixNano()
	}
	t := pt.PtTime()
	if t.IsZero() {
		return time.Now().UnixNano()
	} else {
		return t.UnixNano()
	}
}

func addKey2PtWithVal(in any, key string, value any, dtype ast.DType, kind ptinput.KeyKind) bool {
	pt, err := getPoint(in)
	if err != nil {
		return false
	}

	if key == "_" {
		key = ptinput.Originkey
	}

	switch kind { //nolint:exhaustive
	case ptinput.KindPtTag:
		return pt.SetTag(key, value, dtype)
	default:
		return pt.Set(key, value, dtype)
	}
}

func renamePtKey(in any, to, from string) error {
	if to == "_" {
		to = ptinput.Originkey
	}

	if from == "_" {
		from = ptinput.Originkey
	}

	if to == from {
		return nil
	}

	if in == nil {
		return fmt.Errorf("nil ptr: input")
	}

	pt, err := getPoint(in)
	if err != nil {
		return err
	}

	return pt.RenameKey(from, to)
}

func setPtName(in any, val string) error {
	pt, err := getPoint(in)
	if err != nil {
		return err
	}
	pt.SetPtName(val)
	return nil
}

func getPtName(in any) string {
	pt, err := getPoint(in)
	if err != nil {
		return ""
	}
	return pt.GetPtName()
}

func markPtDrop(in any) error {
	pt, err := getPoint(in)
	if err != nil {
		return err
	}

	pt.MarkDrop(true)

	return nil
}
