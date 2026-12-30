// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package ptinput

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/ptinput/ipdb"
	"github.com/GuanceCloud/pipeline-go/ptinput/plcache"
	"github.com/GuanceCloud/pipeline-go/ptinput/plmap"
	"github.com/GuanceCloud/pipeline-go/ptinput/ptwindow"
	"github.com/GuanceCloud/pipeline-go/ptinput/refertable"
	"github.com/GuanceCloud/pipeline-go/ptinput/utils"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/spf13/cast"
)

// FastVMPoint is an optional zero-boxing extension implemented by *PointView
// and *Pt so Tier 1 Register VM builtins read and write scalar fields without
// boxing values into any.
// Callers must pass scalar vm.Value kinds (Nil/Bool/Int/Float/String) to SetVMValue;
// container values (List/Map) should be normalized or passed via PlInputPt.Set/SetTag.
type FastVMPoint interface {
	PlInputPt
	GetVMValue(key string) (vm.Value, bool)
	SetVMValue(key string, val vm.Value, asTag bool) bool
	DeleteKey(key string)
}

var _ FastVMPoint = (*Pt)(nil)

func pointAnyRaw(x any) (any, error) {
	anyVal, ok := x.(*point.Field_A)
	if !ok {
		return nil, fmt.Errorf("unexpected composite field type %T", x)
	}
	if anyVal == nil || anyVal.A == nil {
		return nil, fmt.Errorf("nil value")
	}

	switch anyVal.A.TypeUrl {
	case point.DictFieldType:
		var m point.Map
		if err := m.Unmarshal(anyVal.A.Value); err != nil {
			return nil, err
		}

		res := make(map[string]any, len(m.Map))
		for k, v := range m.Map {
			if v == nil || v.GetX() == nil {
				res[k] = nil
				continue
			}
			switch v.GetX().(type) {
			case *point.BasicTypes_I:
				res[k] = v.GetI()
			case *point.BasicTypes_U:
				res[k] = v.GetU()
			case *point.BasicTypes_F:
				res[k] = v.GetF()
			case *point.BasicTypes_B:
				res[k] = v.GetB()
			case *point.BasicTypes_D:
				res[k] = v.GetD()
			case *point.BasicTypes_S:
				res[k] = v.GetS()
			default:
				return nil, fmt.Errorf("unknown type %q within map", reflect.TypeOf(v.GetX()).String())
			}
		}
		return res, nil

	case point.ArrayFieldType:
		return point.AnyRaw(anyVal.A)

	default:
		return nil, fmt.Errorf("unknown type %q", anyVal.A.TypeUrl)
	}
}

func normalizePointMapValue(v map[string]any) (any, bool) {
	dict := &point.Map{
		Map: make(map[string]*point.BasicTypes, len(v)),
	}
	for k, elem := range v {
		switch x := elem.(type) {
		case int8:
			dict.Map[k] = &point.BasicTypes{X: &point.BasicTypes_I{I: int64(x)}}
		case uint8:
			dict.Map[k] = &point.BasicTypes{X: &point.BasicTypes_U{U: uint64(x)}}
		case int16:
			dict.Map[k] = &point.BasicTypes{X: &point.BasicTypes_I{I: int64(x)}}
		case uint16:
			dict.Map[k] = &point.BasicTypes{X: &point.BasicTypes_U{U: uint64(x)}}
		case int32:
			dict.Map[k] = &point.BasicTypes{X: &point.BasicTypes_I{I: int64(x)}}
		case uint32:
			dict.Map[k] = &point.BasicTypes{X: &point.BasicTypes_U{U: uint64(x)}}
		case int:
			dict.Map[k] = &point.BasicTypes{X: &point.BasicTypes_I{I: int64(x)}}
		case uint:
			dict.Map[k] = &point.BasicTypes{X: &point.BasicTypes_U{U: uint64(x)}}
		case int64:
			dict.Map[k] = &point.BasicTypes{X: &point.BasicTypes_I{I: x}}
		case uint64:
			dict.Map[k] = &point.BasicTypes{X: &point.BasicTypes_U{U: x}}
		case float64:
			dict.Map[k] = &point.BasicTypes{X: &point.BasicTypes_F{F: x}}
		case float32:
			dict.Map[k] = &point.BasicTypes{X: &point.BasicTypes_F{F: float64(x)}}
		case string:
			dict.Map[k] = &point.BasicTypes{X: &point.BasicTypes_S{S: x}}
		case []byte:
			dict.Map[k] = &point.BasicTypes{X: &point.BasicTypes_D{D: x}}
		case bool:
			dict.Map[k] = &point.BasicTypes{X: &point.BasicTypes_B{B: x}}
		case nil:
			dict.Map[k] = nil
		default:
			return nil, false
		}
	}

	anyVal, err := point.NewAny(dict)
	if err != nil {
		return nil, false
	}
	return anyVal, true
}

func normalizePointFieldValue(v any) (any, bool) {
	switch x := v.(type) {
	case map[string]any:
		return normalizePointMapValue(x)
	default:
		if arr, ok := normalizeListValue(v); ok {
			anyVal, err := point.NewAnyArray(arr...)
			if err != nil {
				return nil, false
			}
			return anyVal, true
		}
		return nil, false
	}
}

type Pt struct {
	pt       *point.Point
	category point.Category

	aggBuckets *plmap.AggBuckets
	ipdb       ipdb.IPdb
	refTable   refertable.PlReferTables
	cache      *plcache.Cache

	subPlpt []PlInputPt

	ptWindowPool       *ptwindow.WindowPool
	winKeyVal          [2][]string
	ptWindowRegistered bool
	ptWinHit           bool

	disableStatusMapping bool

	// status
	drop bool
}

func (pp *Pt) GetStatusMapping() bool {
	return !pp.disableStatusMapping
}

func (pp *Pt) SetStatusMapping(val bool) {
	pp.disableStatusMapping = !val
}

func (pp *Pt) GetPtName() string {
	return pp.pt.Name()
}

func (pp *Pt) SetPtName(name string) {
	pp.pt.SetName(name)
}

func (pp *Pt) Get(k string) (any, ast.DType, error) {
	return pp.get(k, false)
}

func (pp *Pt) GetRaw(k string) (any, ast.DType, error) {
	return pp.get(k, true)
}

func (pp *Pt) get(k string, allowComposite bool) (any, ast.DType, error) {
	kv := pp.pt.KVs().Get(k)
	if kv == nil {
		return nil, ast.Nil, ErrKeyNotExist
	}
	v1, v2 := getVal(kv, allowComposite)
	return v1, v2, nil
}

func (pp *Pt) Set(k string, v any, dtype ast.DType) bool {
	pp._set(k, v, false, false)
	return true
}

func (pp *Pt) SetTag(k string, v any, dtype ast.DType) bool {
	pp._set(k, v, true, false)
	return true
}

type fieldWithS struct {
	f point.Field
	v point.Field_S
}

type fieldWithI struct {
	f point.Field
	v point.Field_I
}

type fieldWithF struct {
	f point.Field
	v point.Field_F
}

type fieldWithB struct {
	f point.Field
	v point.Field_B
}

func newPointField(k string, v any, asTag bool) *point.Field {
	if point.GetPointPool() == nil {
		switch val := v.(type) {
		case string:
			w := &fieldWithS{
				f: point.Field{Key: k, IsTag: asTag},
				v: point.Field_S{S: val},
			}
			w.f.Val = &w.v
			return &w.f
		case int64:
			w := &fieldWithI{
				f: point.Field{Key: k},
				v: point.Field_I{I: val},
			}
			w.f.Val = &w.v
			return &w.f
		case int:
			w := &fieldWithI{
				f: point.Field{Key: k},
				v: point.Field_I{I: int64(val)},
			}
			w.f.Val = &w.v
			return &w.f
		case float64:
			w := &fieldWithF{
				f: point.Field{Key: k},
				v: point.Field_F{F: val},
			}
			w.f.Val = &w.v
			return &w.f
		case bool:
			w := &fieldWithB{
				f: point.Field{Key: k},
				v: point.Field_B{B: val},
			}
			w.f.Val = &w.v
			return &w.f
		}
	}

	kv := point.NewKV(k, v)
	if asTag {
		if _, ok := kv.Val.(*point.Field_S); ok {
			kv.IsTag = true
		}
	}
	return kv
}

func (pp *Pt) _set(k string, v any, asTag bool, asField bool) {
	// replace high level
	kvs := pp.pt.KVs()
	idx := -1
	existAsTag := false
	for i, kv := range kvs {
		if kv.Key == k {
			idx = i
			existAsTag = kv.IsTag
			break
		}
	}
	if existAsTag && !asField {
		asTag = true
	}

	if asTag {
		if _, ok := v.(string); !ok {
			v, _ = normalVal(v, true, false)
		}
	} else {
		switch v.(type) {
		case string, int64, float64, bool:
			// already normalized scalar
		default:
			if normalized, ok := normalizePointFieldValue(v); ok {
				v = normalized
			} else {
				v, _ = normalVal(v, false, false)
			}
		}
	}

	if idx >= 0 {
		existing := kvs[idx]
		if existing.IsTag == asTag {
			switch val := v.(type) {
			case string:
				if f, ok := existing.Val.(*point.Field_S); ok {
					f.S = val
					existing.Type = point.UNSPECIFIED
					existing.Unit = ""
					existing.Description = ""
					return
				}
			case int64:
				if f, ok := existing.Val.(*point.Field_I); ok {
					f.I = val
					existing.Type = point.UNSPECIFIED
					existing.Unit = ""
					existing.Description = ""
					return
				}
			case float64:
				if f, ok := existing.Val.(*point.Field_F); ok {
					f.F = val
					existing.Type = point.UNSPECIFIED
					existing.Unit = ""
					existing.Description = ""
					return
				}
			case bool:
				if f, ok := existing.Val.(*point.Field_B); ok {
					f.B = val
					existing.Type = point.UNSPECIFIED
					existing.Unit = ""
					existing.Description = ""
					return
				}
			}
		}
		kvs[idx] = newPointField(k, v, asTag)
		return
	}

	kvs = append(kvs, newPointField(k, v, asTag))
	pp.pt.PBPoint().Fields = kvs
}

func (pp *Pt) Delete(k string) {
	pp.pt.Del(k)
}

func (pp *Pt) DeleteKey(k string) {
	pp.pt.Del(k)
}

func (pp *Pt) GetVMValue(k string) (vm.Value, bool) {
	kv := pp.pt.KVs().Get(k)
	if kv == nil {
		return vm.Value{}, false
	}
	return kvToVMValue(kv), true
}

func (pp *Pt) SetVMValue(k string, v vm.Value, asTag bool) bool {
	kvs := pp.pt.KVs()
	idx := -1
	existAsTag := false
	for i, kv := range kvs {
		if kv.Key == k {
			idx = i
			existAsTag = kv.IsTag
			break
		}
	}
	if existAsTag {
		asTag = true
	}
	if asTag && v.Kind != vm.KindString {
		v = vm.StringValue(vmValueToTagString(v))
	}
	if idx >= 0 {
		if updatePointFieldVM(kvs[idx], v, asTag) {
			return true
		}
		kvs[idx] = newPointFieldVM(k, v, asTag)
		return true
	}
	kvs = append(kvs, newPointFieldVM(k, v, asTag))
	pp.pt.PBPoint().Fields = kvs
	return true
}

func kvToVMValue(kv *point.Field) vm.Value {
	if kv == nil {
		return vm.NilValue()
	}
	switch kv.Val.(type) {
	case *point.Field_S:
		return vm.StringValue(kv.GetS())
	case *point.Field_I:
		return vm.IntValue(kv.GetI())
	case *point.Field_U:
		return vm.IntValue(int64(kv.GetU()))
	case *point.Field_F:
		return vm.FloatValue(kv.GetF())
	case *point.Field_B:
		return vm.BoolValue(kv.GetB())
	case *point.Field_D:
		return vm.StringValue(string(kv.GetD()))
	case *point.Field_A:
		v, dt := getVal(kv, false)
		if dt == ast.String {
			if s, ok := v.(string); ok {
				return vm.StringValue(s)
			}
		}
		return vm.NilValue()
	default:
		return vm.NilValue()
	}
}

func vmValueToTagString(v vm.Value) string {
	switch v.Kind {
	case vm.KindString:
		return v.Str
	case vm.KindInt:
		return strconv.FormatInt(v.Int(), 10)
	case vm.KindFloat:
		return strconv.FormatFloat(v.Float(), 'f', -1, 64)
	case vm.KindBool:
		return strconv.FormatBool(v.Bool())
	default:
		return ""
	}
}

func vmValueToAny(v vm.Value) (any, ast.DType) {
	switch v.Kind {
	case vm.KindString:
		return v.Str, ast.String
	case vm.KindInt:
		return v.Int(), ast.Int
	case vm.KindFloat:
		return v.Float(), ast.Float
	case vm.KindBool:
		return v.Bool(), ast.Bool
	case vm.KindNil, vm.KindUnbound:
		return nil, ast.Nil
	case vm.KindVoid:
		return nil, ast.Void
	default:
		return nil, ast.Nil
	}
}

func canUpdatePointFieldVM(existing *point.Field, v vm.Value, asTag bool) bool {
	if existing == nil || existing.IsTag != asTag {
		return false
	}
	switch v.Kind {
	case vm.KindString:
		_, ok := existing.Val.(*point.Field_S)
		return ok
	case vm.KindInt:
		_, ok := existing.Val.(*point.Field_I)
		return ok
	case vm.KindFloat:
		_, ok := existing.Val.(*point.Field_F)
		return ok
	case vm.KindBool:
		_, ok := existing.Val.(*point.Field_B)
		return ok
	default:
		return false
	}
}

// clonePointFieldRenamed returns a renamed copy of src whose mutable scalar Val
// wrappers (Field_S/I/F/B) are detached from src so subsequent in-place updates
// on the source slot in pt.KVs() cannot silently overwrite the renamed destination.
// Physical Field_A/Field_D/Field_U wrappers are preserved verbatim (never mutated in place).
func clonePointFieldRenamed(src *point.Field, newKey string, asTag bool) *point.Field {
	if point.GetPointPool() == nil {
		switch v := src.Val.(type) {
		case *point.Field_S:
			w := &fieldWithS{f: *src, v: *v}
			w.f.Key = newKey
			w.f.IsTag = asTag
			w.f.Val = &w.v
			return &w.f
		case *point.Field_I:
			w := &fieldWithI{f: *src, v: *v}
			w.f.Key = newKey
			w.f.IsTag = asTag
			w.f.Val = &w.v
			return &w.f
		case *point.Field_F:
			w := &fieldWithF{f: *src, v: *v}
			w.f.Key = newKey
			w.f.IsTag = asTag
			w.f.Val = &w.v
			return &w.f
		case *point.Field_B:
			w := &fieldWithB{f: *src, v: *v}
			w.f.Key = newKey
			w.f.IsTag = asTag
			w.f.Val = &w.v
			return &w.f
		}
	}
	cp := *src
	cp.Key = newKey
	cp.IsTag = asTag
	switch v := src.Val.(type) {
	case *point.Field_S:
		sv := *v
		cp.Val = &sv
	case *point.Field_I:
		iv := *v
		cp.Val = &iv
	case *point.Field_F:
		fv := *v
		cp.Val = &fv
	case *point.Field_B:
		bv := *v
		cp.Val = &bv
	}
	return &cp
}

func updatePointFieldVM(existing *point.Field, v vm.Value, asTag bool) bool {
	if existing == nil || existing.IsTag != asTag {
		return false
	}
	switch v.Kind {
	case vm.KindString:
		if f, ok := existing.Val.(*point.Field_S); ok {
			f.S = v.Str
			existing.Type = point.UNSPECIFIED
			existing.Unit = ""
			existing.Description = ""
			return true
		}
	case vm.KindInt:
		if f, ok := existing.Val.(*point.Field_I); ok {
			f.I = v.Int()
			existing.Type = point.UNSPECIFIED
			existing.Unit = ""
			existing.Description = ""
			return true
		}
	case vm.KindFloat:
		if f, ok := existing.Val.(*point.Field_F); ok {
			f.F = v.Float()
			existing.Type = point.UNSPECIFIED
			existing.Unit = ""
			existing.Description = ""
			return true
		}
	case vm.KindBool:
		if f, ok := existing.Val.(*point.Field_B); ok {
			f.B = v.Bool()
			existing.Type = point.UNSPECIFIED
			existing.Unit = ""
			existing.Description = ""
			return true
		}
	}
	return false
}

func newPointFieldVM(k string, v vm.Value, asTag bool) *point.Field {
	if asTag && v.Kind != vm.KindString {
		v = vm.StringValue(vmValueToTagString(v))
	}
	if point.GetPointPool() == nil {
		switch v.Kind {
		case vm.KindString:
			w := &fieldWithS{
				f: point.Field{Key: k, IsTag: asTag},
				v: point.Field_S{S: v.Str},
			}
			w.f.Val = &w.v
			return &w.f
		case vm.KindInt:
			w := &fieldWithI{
				f: point.Field{Key: k},
				v: point.Field_I{I: v.Int()},
			}
			w.f.Val = &w.v
			return &w.f
		case vm.KindFloat:
			w := &fieldWithF{
				f: point.Field{Key: k},
				v: point.Field_F{F: v.Float()},
			}
			w.f.Val = &w.v
			return &w.f
		case vm.KindBool:
			w := &fieldWithB{
				f: point.Field{Key: k},
				v: point.Field_B{B: v.Bool()},
			}
			w.f.Val = &w.v
			return &w.f
		case vm.KindNil, vm.KindVoid, vm.KindUnbound:
			return point.NewKV(k, nil)
		}
	}

	switch v.Kind {
	case vm.KindString:
		kv := point.NewKV(k, v.Str)
		if asTag {
			kv.IsTag = true
		}
		return kv
	case vm.KindInt:
		return point.NewKV(k, v.Int())
	case vm.KindFloat:
		return point.NewKV(k, v.Float())
	case vm.KindBool:
		return point.NewKV(k, v.Bool())
	default:
		return point.NewKV(k, nil)
	}
}

func (pp *Pt) RenameKey(from, to string) error {
	if from == to {
		return nil
	}

	idxFrom, idxTo := -1, -1
	kvs := pp.pt.KVs()
	for i := range kvs {
		switch kvs[i].Key {
		case from:
			idxFrom = i
		case to:
			idxTo = i
		}
	}
	if idxFrom < 0 {
		return nil
	}
	kvs[idxFrom].Key = to
	if idxTo >= 0 {
		tail := len(kvs) - 1
		kvs[idxTo] = kvs[tail]
		kvs = kvs[:tail]
	}
	pp.pt.PBPoint().Fields = kvs

	return nil
}

func (pp *Pt) MarkDrop(drop bool) {
	pp.drop = drop
}

func (pp *Pt) Dropped() bool {
	return pp.drop
}

func (pp *Pt) PtTime() time.Time {
	return pp.pt.Time()
}

func (pp *Pt) Category() point.Category {
	return pp.category
}

func (pp *Pt) Tags() map[string]string {
	kvs := pp.pt.KVs()
	tagCount := 0
	for _, kv := range kvs {
		if kv.IsTag {
			if _, ok := kv.Val.(*point.Field_S); ok {
				tagCount++
			}
		}
	}
	tags := make(map[string]string, tagCount)
	for _, kv := range kvs {
		if kv.IsTag {
			if _, ok := kv.Val.(*point.Field_S); ok {
				tags[kv.Key] = kv.GetS()
			}
		}
	}
	return tags
}

func (pp *Pt) Fields() map[string]any {
	kvs := pp.pt.KVs()
	fieldCount := 0
	for _, kv := range kvs {
		if !kv.IsTag {
			fieldCount++
		}
	}
	fields := make(map[string]any, fieldCount)
	for _, kv := range kvs {
		if !kv.IsTag {
			fields[kv.Key] = kv.Raw()
		}
	}
	return fields
}

func (pp *Pt) Point() *point.Point {
	return pp.pt
}

func (pp *Pt) KeyTime2Time() {
	if v, _, err := pp.Get("time"); err == nil {
		if nanots, ok := v.(int64); ok && nanots != 0 {
			pp.pt.PBPoint().Time = nanots
		}
		pp.Delete("time")
	}
}

func PtWrap(cat point.Category, pt *point.Point) *Pt {
	return &Pt{
		category: cat,
		pt:       pt,
	}
}

func getVal(kv *point.Field, allowComposite bool) (any, ast.DType) {
	if kv == nil {
		return nil, ast.Nil
	}

	var dt ast.DType
	var val any

	switch kv.Val.(type) {
	case *point.Field_I:
		return kv.GetI(), ast.Int
	case *point.Field_U:
		return int64(kv.GetU()), ast.Int
	case *point.Field_F:
		return kv.GetF(), ast.Float
	case *point.Field_B:
		return kv.GetB(), ast.Bool
	case *point.Field_D:
		return string(kv.GetD()), ast.String
	case *point.Field_S:
		return kv.GetS(), ast.String

	case *point.Field_A:
		v, err := pointAnyRaw(kv.Val)
		if err != nil {
			return nil, ast.Nil
		}
		switch v.(type) {
		case map[string]any:
			val, dt = v, ast.Map
		default:
			if arr, ok := normalizeListValue(v); ok {
				val, dt = arr, ast.List
			} else {
				return nil, ast.Nil
			}
		}
	default:
		return nil, ast.Nil
	}

	if !allowComposite {
		if dt == ast.Map || dt == ast.List {
			if v, err := Conv2String(val, dt); err == nil {
				return v, ast.String
			}
		}
	} else {
		return val, dt
	}

	return val, dt
}

func normalVal(v any, conv2Str bool, allowComposite bool) (any, ast.DType) {
	var val any
	var dt ast.DType
	switch v := v.(type) {
	case string:
		val, dt = v, ast.String
	case int64:
		val, dt = v, ast.Int
	case int32, int8, int16, int,
		uint, uint16, uint32, uint64, uint8:
		val, dt = cast.ToInt64(v), ast.Int
	case float64:
		val, dt = v, ast.Float
	case float32:
		val, dt = cast.ToFloat64(v), ast.Float
	case bool:
		val, dt = v, ast.Bool
	case map[string]any:
		val, dt = v, ast.Map
	case []byte:
		val, dt = string(v), ast.String
	default:
		if arr, ok := normalizeListValue(v); ok {
			val, dt = arr, ast.List
		} else {
			val, dt = nil, ast.Nil
		}
	}

	if conv2Str {
		if dt == ast.Nil {
			return "", ast.String
		}
		if v, err := Conv2String(val, dt); err == nil {
			return v, ast.String
		} else {
			return "", ast.String
		}
	} else {
		if !allowComposite {
			if dt == ast.Map || dt == ast.List {
				if v, err := Conv2String(val, dt); err == nil {
					return v, ast.String
				} else {
					return nil, ast.Nil
				}
			}
		}
		return val, dt
	}
}

func Conv2String(v any, dtype ast.DType) (string, error) {
	switch dtype { //nolint:exhaustive
	case ast.String:
		if s, ok := v.(string); ok {
			return s, nil
		}
		return cast.ToString(v), nil
	case ast.Int:
		if i, ok := v.(int64); ok {
			return strconv.FormatInt(i, 10), nil
		}
		return cast.ToString(v), nil
	case ast.Float:
		if f, ok := v.(float64); ok {
			return strconv.FormatFloat(f, 'f', -1, 64), nil
		}
		return cast.ToString(v), nil
	case ast.Bool:
		if b, ok := v.(bool); ok {
			return strconv.FormatBool(b), nil
		}
		return cast.ToString(v), nil
	case ast.List, ast.Map:
		res, err := json.Marshal(v)
		return string(res), err
	case ast.Nil:
		return "", nil
	default:
		return "", fmt.Errorf("unsupported data type %d", dtype)
	}
}

func NewPlPt(cat point.Category, name string,
	tags map[string]string, fields map[string]any, ptTime time.Time,
) PlInputPt {
	kvs := make(point.KVs, 0, len(tags)+len(fields))
	for k, v := range tags {
		kvs = append(kvs, newPointField(k, v, true))
	}
	for k, v := range fields {
		if _, isTag := tags[k]; isTag {
			continue
		}
		kvs = append(kvs, newPointField(k, v, false))
	}

	opt := utils.PtCatOption(cat)

	if !ptTime.IsZero() {
		opt = append(opt, point.WithTime(ptTime))
	}

	pt := point.NewPoint(name, kvs, opt...)
	return &Pt{
		pt:       pt,
		category: cat,
	}
}
