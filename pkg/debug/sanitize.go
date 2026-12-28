// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

package debug

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"sort"
)

const (
	maxDebugSanitizeDepth = 64
	maxDebugSanitizeNodes = 16_384
	maxDebugSanitizeBytes = 2 << 20 // 2 MiB cumulative serialized budget
	maxCloneInputDepth    = 64
	maxCloneInputNodes    = 262_144 // 256K nodes cumulative clone/norm guard against DAG & cyclic-slice bombs
)

var (
	typeMapStringAny        = reflect.TypeOf((map[string]any)(nil))
	typeSliceAny            = reflect.TypeOf(([]any)(nil))
	typeMapStringString     = reflect.TypeOf((map[string]string)(nil))
	typeSliceJSONNumber     = reflect.TypeOf(([]json.Number)(nil))
	typeMapStringJSONNumber = reflect.TypeOf((map[string]json.Number)(nil))
	typeJSONNumber          = reflect.TypeOf(json.Number(""))
)

type visitKey struct {
	typ  reflect.Type
	kind reflect.Kind
	ptr  uintptr
	len  int
}

type sanitizeBudget struct {
	nodes    int
	bytes    int
	maxNodes int
	maxBytes int
	maxDepth int
	visiting map[visitKey]struct{}
}

func newSanitizeBudget() *sanitizeBudget {
	return &sanitizeBudget{
		maxNodes: maxDebugSanitizeNodes,
		maxBytes: maxDebugSanitizeBytes,
		maxDepth: maxDebugSanitizeDepth,
		visiting: make(map[visitKey]struct{}, 8),
	}
}

func (b *sanitizeBudget) consume(extraBytes int) bool {
	b.nodes++
	if extraBytes > 0 {
		b.bytes += extraBytes
	}
	return b.nodes <= b.maxNodes && b.bytes <= b.maxBytes
}

// sanitizeDebugValue returns a cycle-safe, depth-bounded, total-node-bounded,
// and total-byte-bounded JSON-safe copy of v. Unlike per-branch sanitizers,
// cumulative node and byte budgets prevent exponential shared-DAG memory bombs.
func sanitizeDebugValue(v any) any {
	b := newSanitizeBudget()
	return b.sanitize(v, 0)
}

// sanitizeDebugMap returns a bounded, cycle-safe, JSON-safe copy of m.
func sanitizeDebugMap(m map[string]any) map[string]any {
	if len(m) == 0 {
		return map[string]any{}
	}
	b := newSanitizeBudget()
	res := b.sanitize(m, 0)
	if out, ok := res.(map[string]any); ok {
		return out
	}
	return map[string]any{}
}

func (b *sanitizeBudget) sanitize(v any, depth int) any {
	if b.nodes >= b.maxNodes || b.bytes >= b.maxBytes {
		return "<truncated>"
	}
	if v == nil {
		b.consume(4)
		return nil
	}
	if depth > b.maxDepth {
		b.consume(12)
		return "<max-depth>"
	}

	switch x := v.(type) {
	case bool:
		b.consume(5)
		return x
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		b.consume(16)
		return x
	case float32:
		b.consume(16)
		return sanitizeFloat64(float64(x))
	case float64:
		b.consume(16)
		return sanitizeFloat64(x)
	case json.Number:
		b.consume(len(x) + 2)
		return normalizeJSONNumber(x)
	case string:
		rem := b.maxBytes - b.bytes
		if rem <= 0 {
			return "<truncated>"
		}
		if len(x) > rem {
			b.consume(rem)
			return x[:rem] + "<truncated>"
		}
		b.consume(len(x) + 2)
		return x
	case []byte:
		return b.sanitize(string(x), depth)
	case map[string]any:
		return b.sanitizeMapStringAny(x, depth)
	case []any:
		return b.sanitizeSliceAny(x, depth)
	case map[string]string:
		if !b.consume(2) {
			return "<truncated>"
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(map[string]any, min(len(keys), 64))
		for _, k := range keys {
			if !b.consume(len(k) + 4) {
				out["__truncated__"] = true
				break
			}
			out[k] = b.sanitize(x[k], depth+1)
		}
		return out
	case []string:
		if !b.consume(2) {
			return "<truncated>"
		}
		out := make([]any, 0, min(len(x), 64))
		for _, elem := range x {
			if b.nodes >= b.maxNodes || b.bytes >= b.maxBytes {
				out = append(out, "<truncated>")
				break
			}
			out = append(out, b.sanitize(elem, depth+1))
		}
		return out
	}

	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Map:
		if rv.IsNil() {
			if !b.consume(4) {
				return "<truncated>"
			}
			return nil
		}
		key := visitKey{typ: rv.Type(), kind: reflect.Map, ptr: rv.Pointer()}
		if _, seen := b.visiting[key]; seen {
			b.consume(8)
			return "<cycle>"
		}
		b.visiting[key] = struct{}{}
		defer delete(b.visiting, key)

		if !b.consume(2) {
			return "<truncated>"
		}
		out := make(map[string]any, min(rv.Len(), 64))
		iter := rv.MapRange()
		for iter.Next() {
			if b.nodes >= b.maxNodes || b.bytes >= b.maxBytes {
				out["__truncated__"] = true
				break
			}
			ks := fmt.Sprint(iter.Key().Interface())
			if !b.consume(len(ks) + 4) {
				out["__truncated__"] = true
				break
			}
			out[ks] = b.sanitize(iter.Value().Interface(), depth+1)
		}
		return out

	case reflect.Slice, reflect.Array:
		if rv.Kind() == reflect.Slice && rv.IsNil() {
			if !b.consume(2) {
				return "<truncated>"
			}
			return []any{}
		}
		var key visitKey
		hasPtr := rv.Kind() == reflect.Slice && rv.Len() > 0
		if hasPtr {
			key = visitKey{typ: rv.Type(), kind: reflect.Slice, ptr: rv.Pointer(), len: rv.Len()}
			if _, seen := b.visiting[key]; seen {
				b.consume(8)
				return "<cycle>"
			}
			b.visiting[key] = struct{}{}
			defer delete(b.visiting, key)
		}
		if !b.consume(2) {
			return "<truncated>"
		}
		out := make([]any, 0, min(rv.Len(), 64))
		for i := 0; i < rv.Len(); i++ {
			if b.nodes >= b.maxNodes || b.bytes >= b.maxBytes {
				out = append(out, "<truncated>")
				break
			}
			out = append(out, b.sanitize(rv.Index(i).Interface(), depth+1))
		}
		return out

	default:
		s := fmt.Sprint(v)
		return b.sanitize(s, depth)
	}
}

func (b *sanitizeBudget) sanitizeMapStringAny(m map[string]any, depth int) any {
	if m == nil {
		if !b.consume(2) {
			return "<truncated>"
		}
		return map[string]any{}
	}
	ptr := reflect.ValueOf(m).Pointer()
	key := visitKey{typ: typeMapStringAny, kind: reflect.Map, ptr: ptr}
	if _, seen := b.visiting[key]; seen {
		b.consume(8)
		return "<cycle>"
	}
	b.visiting[key] = struct{}{}
	defer delete(b.visiting, key)

	if !b.consume(2) {
		return "<truncated>"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make(map[string]any, min(len(keys), 64))
	for _, k := range keys {
		if b.nodes >= b.maxNodes || b.bytes >= b.maxBytes {
			out["__truncated__"] = true
			break
		}
		if !b.consume(len(k) + 4) {
			out["__truncated__"] = true
			break
		}
		out[k] = b.sanitize(m[k], depth+1)
	}
	return out
}

func (b *sanitizeBudget) sanitizeSliceAny(s []any, depth int) any {
	if len(s) == 0 {
		b.consume(2)
		return []any{}
	}
	ptr := reflect.ValueOf(s).Pointer()
	key := visitKey{typ: typeSliceAny, kind: reflect.Slice, ptr: ptr, len: len(s)}
	if _, seen := b.visiting[key]; seen {
		b.consume(8)
		return "<cycle>"
	}
	b.visiting[key] = struct{}{}
	defer delete(b.visiting, key)

	if !b.consume(2) {
		return "<truncated>"
	}
	out := make([]any, 0, min(len(s), 64))
	for _, elem := range s {
		if b.nodes >= b.maxNodes || b.bytes >= b.maxBytes {
			out = append(out, "<truncated>")
			break
		}
		out = append(out, b.sanitize(elem, depth+1))
	}
	return out
}

func sanitizeFloat64(f float64) any {
	if math.IsNaN(f) {
		return "NaN"
	}
	if math.IsInf(f, 1) {
		return "+Inf"
	}
	if math.IsInf(f, -1) {
		return "-Inf"
	}
	return f
}

type cloneState struct {
	visiting map[visitKey]struct{}
	memo     map[visitKey]any
	nodes    int
}

func newCloneState() *cloneState {
	return &cloneState{
		visiting: make(map[visitKey]struct{}, 8),
		memo:     make(map[visitKey]any, 8),
	}
}

func (c *cloneState) step() bool {
	if c.nodes >= maxCloneInputNodes {
		return false
	}
	c.nodes++
	return true
}

func (c *cloneState) remaining() int {
	if c.nodes >= maxCloneInputNodes {
		return 0
	}
	return maxCloneInputNodes - c.nodes
}

// deepCloneInputMap creates an independent deep copy of a caller's input map
// WITHOUT truncating normal keys or injecting synthetic "__truncated__" keys,
// while remaining cycle-safe, depth-bounded, budget-bounded, DAG-memoized, and
// cloning typed slices/maps (seamlessly promoting nested json.Number containers)
// so caller memory is never aliased or mutated.
func deepCloneInputMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	st := newCloneState()
	res, _ := st.clone(m, 0)
	if out, ok := res.(map[string]any); ok {
		return out
	}
	return map[string]any{}
}

func (c *cloneState) clone(v any, depth int) (val any, uncacheable bool) {
	if v == nil {
		if !c.step() {
			return "<truncated>", true
		}
		return nil, false
	}
	switch x := v.(type) {
	case bool, string, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		if !c.step() {
			return "<truncated>", true
		}
		return x, false
	case json.Number:
		if !c.step() {
			return "<truncated>", true
		}
		return normalizeJSONNumber(x), false
	}
	if !c.step() {
		return "<truncated>", true
	}
	if depth > maxCloneInputDepth {
		return "<max-depth>", true
	}
	switch x := v.(type) {
	case []byte:
		if x == nil {
			return nil, false
		}
		cp := make([]byte, len(x))
		copy(cp, x)
		return cp, false
	case []string:
		if x == nil {
			return nil, false
		}
		cp := make([]string, len(x))
		copy(cp, x)
		return cp, false
	case []int:
		if x == nil {
			return nil, false
		}
		cp := make([]int, len(x))
		copy(cp, x)
		return cp, false
	case []int64:
		if x == nil {
			return nil, false
		}
		cp := make([]int64, len(x))
		copy(cp, x)
		return cp, false
	case []int32:
		if x == nil {
			return nil, false
		}
		cp := make([]int32, len(x))
		copy(cp, x)
		return cp, false
	case []uint64:
		if x == nil {
			return nil, false
		}
		cp := make([]uint64, len(x))
		copy(cp, x)
		return cp, false
	case []float64:
		if x == nil {
			return nil, false
		}
		cp := make([]float64, len(x))
		copy(cp, x)
		return cp, false
	case []float32:
		if x == nil {
			return nil, false
		}
		cp := make([]float32, len(x))
		copy(cp, x)
		return cp, false
	case []bool:
		if x == nil {
			return nil, false
		}
		cp := make([]bool, len(x))
		copy(cp, x)
		return cp, false
	case []json.Number:
		if x == nil {
			return nil, false
		}
		if len(x) == 0 {
			return []any{}, false
		}
		key := visitKey{typ: typeSliceJSONNumber, kind: reflect.Slice, ptr: reflect.ValueOf(x).Pointer(), len: len(x)}
		if cached, ok := c.memo[key]; ok {
			return cached, false
		}
		rem := c.remaining()
		if rem == 0 {
			return "<truncated>", true
		}
		out := make([]any, 0, min(len(x), rem))
		subUnc := false
		for _, num := range x {
			if !c.step() {
				out = append(out, "<truncated>")
				subUnc = true
				break
			}
			out = append(out, normalizeJSONNumber(num))
		}
		if !subUnc {
			c.memo[key] = out
		}
		return out, subUnc
	case map[string]json.Number:
		if x == nil {
			return nil, false
		}
		key := visitKey{typ: typeMapStringJSONNumber, kind: reflect.Map, ptr: reflect.ValueOf(x).Pointer()}
		if cached, ok := c.memo[key]; ok {
			return cached, false
		}
		rem := c.remaining()
		if rem == 0 && len(x) > 0 {
			return "<truncated>", true
		}
		out := make(map[string]any, min(len(x), max(rem, 0)))
		subUnc := false
		for k, num := range x {
			if !c.step() {
				subUnc = true
				break
			}
			out[k] = normalizeJSONNumber(num)
		}
		if !subUnc {
			c.memo[key] = out
		}
		return out, subUnc
	case map[string]string:
		if x == nil {
			return nil, false
		}
		key := visitKey{typ: typeMapStringString, kind: reflect.Map, ptr: reflect.ValueOf(x).Pointer()}
		if cached, ok := c.memo[key]; ok {
			return cached, false
		}
		rem := c.remaining()
		if rem == 0 && len(x) > 0 {
			return "<truncated>", true
		}
		out := make(map[string]string, min(len(x), max(rem, 0)))
		subUnc := false
		for k, val := range x {
			if !c.step() {
				subUnc = true
				break
			}
			out[k] = val
		}
		if !subUnc {
			c.memo[key] = out
		}
		return out, subUnc
	case map[string]any:
		if x == nil {
			return nil, false
		}
		key := visitKey{typ: typeMapStringAny, kind: reflect.Map, ptr: reflect.ValueOf(x).Pointer()}
		if _, seen := c.visiting[key]; seen {
			return "<cycle>", true
		}
		if cached, ok := c.memo[key]; ok {
			return cached, false
		}
		c.visiting[key] = struct{}{}
		defer delete(c.visiting, key)
		rem := c.remaining()
		out := make(map[string]any, min(len(x), rem))
		subUnc := false
		for k, elem := range x {
			if c.remaining() == 0 {
				subUnc = true
				break
			}
			cv, unc := c.clone(elem, depth+1)
			if unc {
				subUnc = true
			}
			out[k] = cv
		}
		if !subUnc {
			c.memo[key] = out
		}
		return out, subUnc
	case []any:
		if x == nil {
			return nil, false
		}
		if len(x) == 0 {
			return []any{}, false
		}
		key := visitKey{typ: typeSliceAny, kind: reflect.Slice, ptr: reflect.ValueOf(x).Pointer(), len: len(x)}
		if _, seen := c.visiting[key]; seen {
			return "<cycle>", true
		}
		if cached, ok := c.memo[key]; ok {
			return cached, false
		}
		rem := c.remaining()
		if rem == 0 {
			return "<truncated>", true
		}
		c.visiting[key] = struct{}{}
		defer delete(c.visiting, key)
		out := make([]any, 0, min(len(x), rem))
		subUnc := false
		for _, elem := range x {
			if c.remaining() == 0 {
				out = append(out, "<truncated>")
				subUnc = true
				break
			}
			cv, unc := c.clone(elem, depth+1)
			if unc {
				subUnc = true
			}
			out = append(out, cv)
		}
		if !subUnc {
			c.memo[key] = out
		}
		return out, subUnc
	}

	// Reflect fallback for any other typed slice/map so caller memory is never aliased,
	// distinct named types never collide in c.memo, and nested json.Number containers
	// seamlessly promote to []any / map[string]any instead of dropping or zero-filling data.
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice:
		if rv.IsNil() {
			return v, false
		}
		if rv.Len() == 0 {
			return reflect.MakeSlice(rv.Type(), 0, 0).Interface(), false
		}
		key := visitKey{typ: rv.Type(), kind: reflect.Slice, ptr: rv.Pointer(), len: rv.Len()}
		if _, seen := c.visiting[key]; seen {
			return "<cycle>", true
		}
		if cached, ok := c.memo[key]; ok {
			return cached, false
		}
		rem := c.remaining()
		if rem == 0 {
			return "<truncated>", true
		}
		c.visiting[key] = struct{}{}
		defer delete(c.visiting, key)

		elemType := rv.Type().Elem()
		allocCap := min(rv.Len(), rem)
		typedOut := reflect.MakeSlice(rv.Type(), 0, allocCap)
		var promoted []any
		subUnc := false

		promote := func() {
			if promoted != nil {
				return
			}
			promoted = make([]any, typedOut.Len(), allocCap)
			for j := 0; j < typedOut.Len(); j++ {
				promoted[j] = typedOut.Index(j).Interface()
			}
		}

		for i := 0; i < rv.Len(); i++ {
			if elemType == typeJSONNumber {
				if !c.step() {
					subUnc = true
					break
				}
				typedOut = reflect.Append(typedOut, rv.Index(i))
				continue
			}
			if c.remaining() == 0 {
				promote()
				promoted = append(promoted, "<truncated>")
				subUnc = true
				break
			}
			elem, unc := c.clone(rv.Index(i).Interface(), depth+1)
			if unc {
				subUnc = true
			}
			if promoted != nil {
				promoted = append(promoted, elem)
				continue
			}
			if elem == nil {
				typedOut = reflect.Append(typedOut, reflect.Zero(elemType))
				continue
			}
			ev := reflect.ValueOf(elem)
			if ev.Type().AssignableTo(elemType) {
				typedOut = reflect.Append(typedOut, ev)
			} else {
				promote()
				promoted = append(promoted, elem)
			}
		}

		var res any
		if promoted != nil {
			res = promoted
		} else {
			res = typedOut.Interface()
		}
		if !subUnc {
			c.memo[key] = res
		}
		return res, subUnc

	case reflect.Map:
		if rv.IsNil() {
			return v, false
		}
		key := visitKey{typ: rv.Type(), kind: reflect.Map, ptr: rv.Pointer()}
		if _, seen := c.visiting[key]; seen {
			return "<cycle>", true
		}
		if cached, ok := c.memo[key]; ok {
			return cached, false
		}
		rem := c.remaining()
		if rem == 0 && rv.Len() > 0 {
			return "<truncated>", true
		}
		c.visiting[key] = struct{}{}
		defer delete(c.visiting, key)

		elemType := rv.Type().Elem()
		keyIsString := rv.Type().Key().Kind() == reflect.String
		allocCap := min(rv.Len(), rem)
		typedOut := reflect.MakeMapWithSize(rv.Type(), allocCap)
		var promotedStr map[string]any
		var promotedAny map[any]any
		subUnc := false

		promote := func() {
			if promotedStr != nil || promotedAny != nil {
				return
			}
			if keyIsString {
				promotedStr = make(map[string]any, allocCap)
				it := typedOut.MapRange()
				for it.Next() {
					promotedStr[it.Key().String()] = it.Value().Interface()
				}
			} else {
				promotedAny = make(map[any]any, allocCap)
				it := typedOut.MapRange()
				for it.Next() {
					promotedAny[it.Key().Interface()] = it.Value().Interface()
				}
			}
		}

		iter := rv.MapRange()
		for iter.Next() {
			if elemType == typeJSONNumber {
				if !c.step() {
					subUnc = true
					break
				}
				typedOut.SetMapIndex(iter.Key(), iter.Value())
				continue
			}
			if c.remaining() == 0 {
				subUnc = true
				break
			}
			val, unc := c.clone(iter.Value().Interface(), depth+1)
			if unc {
				subUnc = true
			}
			if promotedStr != nil {
				promotedStr[iter.Key().String()] = val
				continue
			}
			if promotedAny != nil {
				promotedAny[iter.Key().Interface()] = val
				continue
			}
			if val == nil {
				typedOut.SetMapIndex(iter.Key(), reflect.Zero(elemType))
				continue
			}
			ev := reflect.ValueOf(val)
			if ev.Type().AssignableTo(elemType) {
				typedOut.SetMapIndex(iter.Key(), ev)
			} else {
				promote()
				if promotedStr != nil {
					promotedStr[iter.Key().String()] = val
				} else {
					promotedAny[iter.Key().Interface()] = val
				}
			}
		}

		var res any
		switch {
		case promotedStr != nil:
			res = promotedStr
		case promotedAny != nil:
			res = promotedAny
		default:
			res = typedOut.Interface()
		}
		if !subUnc {
			c.memo[key] = res
		}
		return res, subUnc

	default:
		return v, false
	}
}

// decodeJSONPreserveInts decodes a single JSON value using json.Decoder.UseNumber()
// so integer values inside dynamic map[string]any / []any fields are preserved as
// int64 instead of being coerced to float64, rejecting any trailing garbage tokens.
func decodeJSONPreserveInts(body []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON token")
		}
		return fmt.Errorf("unexpected trailing data after JSON body: %w", err)
	}
	return nil
}

func normalizeJSONNumber(n json.Number) any {
	if i, err := n.Int64(); err == nil {
		return i
	}
	if f, err := n.Float64(); err == nil {
		return f
	}
	return n.String()
}

func normalizeScalarJSONNumber(v any) any {
	if n, ok := v.(json.Number); ok {
		return normalizeJSONNumber(n)
	}
	return v
}

type normMemoEntry struct {
	val     any
	changed bool
}

type normState struct {
	visiting map[visitKey]struct{}
	memo     map[visitKey]normMemoEntry
	nodes    int
}

func newNormState() *normState {
	return &normState{
		visiting: make(map[visitKey]struct{}, 8),
		memo:     make(map[visitKey]normMemoEntry, 8),
	}
}

func (n *normState) step() bool {
	if n.nodes >= maxCloneInputNodes {
		return false
	}
	n.nodes++
	return true
}

func (n *normState) remaining() int {
	if n.nodes >= maxCloneInputNodes {
		return 0
	}
	return maxCloneInputNodes - n.nodes
}

// normalizeJSONNumbersValue returns a copy-on-write normalized view of v where
// any json.Number values (including nested typed containers like [][]json.Number
// or map[string][]json.Number) are converted to int64 (when exact) or float64.
// It NEVER mutates caller-owned maps or slices in place, memoizes shared DAGs in
// O(V+E), enforces cumulative node/depth bounds (including nil elements and
// pre-allocation caps), and breaks cyclic back-edges cleanly with "<cycle>".
func normalizeJSONNumbersValue(v any) any {
	switch x := v.(type) {
	case nil, bool, string, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, []byte:
		return v
	case json.Number:
		return normalizeJSONNumber(x)
	default:
		st := newNormState()
		out, _, _ := st.norm(v, 0)
		return out
	}
}

func (n *normState) norm(v any, depth int) (val any, changed bool, uncacheable bool) {
	if v == nil {
		if !n.step() {
			return "<truncated>", true, true
		}
		return nil, false, false
	}
	switch x := v.(type) {
	case bool, string, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		if !n.step() {
			return "<truncated>", true, true
		}
		return x, false, false
	case json.Number:
		if !n.step() {
			return "<truncated>", true, true
		}
		return normalizeJSONNumber(x), true, false
	case []byte, []string, []int, []int64, []int32, []uint64, []float64, []float32, []bool, map[string]string:
		if !n.step() {
			return "<truncated>", true, true
		}
		return v, false, false
	}
	if !n.step() {
		return "<truncated>", true, true
	}
	if depth > maxCloneInputDepth {
		return "<max-depth>", true, true
	}

	switch x := v.(type) {
	case []json.Number:
		if x == nil {
			return nil, false, false
		}
		if len(x) == 0 {
			return []any{}, true, false
		}
		key := visitKey{typ: typeSliceJSONNumber, kind: reflect.Slice, ptr: reflect.ValueOf(x).Pointer(), len: len(x)}
		if cached, ok := n.memo[key]; ok {
			return cached.val, cached.changed, false
		}
		rem := n.remaining()
		if rem == 0 {
			return "<truncated>", true, true
		}
		out := make([]any, 0, min(len(x), rem))
		subUnc := false
		for _, num := range x {
			if !n.step() {
				out = append(out, "<truncated>")
				subUnc = true
				break
			}
			out = append(out, normalizeJSONNumber(num))
		}
		if !subUnc {
			n.memo[key] = normMemoEntry{val: out, changed: true}
		}
		return out, true, subUnc

	case map[string]json.Number:
		if x == nil {
			return nil, false, false
		}
		key := visitKey{typ: typeMapStringJSONNumber, kind: reflect.Map, ptr: reflect.ValueOf(x).Pointer()}
		if cached, ok := n.memo[key]; ok {
			return cached.val, cached.changed, false
		}
		rem := n.remaining()
		if rem == 0 && len(x) > 0 {
			return "<truncated>", true, true
		}
		out := make(map[string]any, min(len(x), rem))
		subUnc := false
		for k, num := range x {
			if !n.step() {
				subUnc = true
				break
			}
			out[k] = normalizeJSONNumber(num)
		}
		if !subUnc {
			n.memo[key] = normMemoEntry{val: out, changed: true}
		}
		return out, true, subUnc

	case map[string]any:
		if x == nil {
			return nil, false, false
		}
		key := visitKey{typ: typeMapStringAny, kind: reflect.Map, ptr: reflect.ValueOf(x).Pointer()}
		if _, seen := n.visiting[key]; seen {
			return "<cycle>", true, true
		}
		if cached, ok := n.memo[key]; ok {
			return cached.val, cached.changed, false
		}
		if n.remaining() == 0 && len(x) > 0 {
			return "<truncated>", true, true
		}
		n.visiting[key] = struct{}{}
		defer delete(n.visiting, key)

		var out map[string]any
		subUnc := false
		visitedKeys := 0
		for k, elem := range x {
			if n.remaining() == 0 {
				return "<truncated>", true, true
			}
			nv, ch, unc := n.norm(elem, depth+1)
			if unc {
				subUnc = true
			}
			if ch && out == nil {
				if len(x) > visitedKeys+1+n.remaining() {
					return "<truncated>", true, true
				}
				out = make(map[string]any, len(x))
				for k2, v2 := range x {
					out[k2] = v2
				}
			}
			if out != nil {
				out[k] = nv
			}
			visitedKeys++
		}
		var res any = x
		resChanged := false
		if out != nil {
			res = out
			resChanged = true
		}
		if !subUnc {
			n.memo[key] = normMemoEntry{val: res, changed: resChanged}
		}
		return res, resChanged, subUnc

	case []any:
		if len(x) == 0 {
			return x, false, false
		}
		key := visitKey{typ: typeSliceAny, kind: reflect.Slice, ptr: reflect.ValueOf(x).Pointer(), len: len(x)}
		if _, seen := n.visiting[key]; seen {
			return "<cycle>", true, true
		}
		if cached, ok := n.memo[key]; ok {
			return cached.val, cached.changed, false
		}
		if n.remaining() == 0 {
			return "<truncated>", true, true
		}
		n.visiting[key] = struct{}{}
		defer delete(n.visiting, key)

		var out []any
		subUnc := false
		for i, elem := range x {
			if n.remaining() == 0 {
				if out == nil {
					out = make([]any, i+1)
					copy(out, x[:i])
					out[i] = "<truncated>"
				} else {
					out = append(out, "<truncated>")
				}
				subUnc = true
				break
			}
			nv, ch, unc := n.norm(elem, depth+1)
			if unc {
				subUnc = true
			}
			if ch && out == nil {
				// Bound allocation strictly to elements already seen + remaining budget.
				allocCap := min(len(x), i+1+n.remaining())
				out = make([]any, i, allocCap)
				copy(out, x[:i])
			}
			if out != nil {
				out = append(out, nv)
			}
		}
		var res any = x
		resChanged := false
		if out != nil {
			res = out
			resChanged = true
		}
		if !subUnc {
			n.memo[key] = normMemoEntry{val: res, changed: resChanged}
		}
		return res, resChanged, subUnc
	}

	// Reflect fallback so nested typed containers like [][]json.Number or
	// map[string][]json.Number normalize cleanly without mutating caller memory.
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice:
		if rv.IsNil() || rv.Len() == 0 {
			return v, false, false
		}
		key := visitKey{typ: rv.Type(), kind: reflect.Slice, ptr: rv.Pointer(), len: rv.Len()}
		if _, seen := n.visiting[key]; seen {
			return "<cycle>", true, true
		}
		if cached, ok := n.memo[key]; ok {
			return cached.val, cached.changed, false
		}
		if n.remaining() == 0 {
			return "<truncated>", true, true
		}
		n.visiting[key] = struct{}{}
		defer delete(n.visiting, key)

		var out []any
		subUnc := false
		for i := 0; i < rv.Len(); i++ {
			if n.remaining() == 0 {
				if out == nil {
					out = make([]any, i+1)
					for j := 0; j < i; j++ {
						out[j] = rv.Index(j).Interface()
					}
					out[i] = "<truncated>"
				} else {
					out = append(out, "<truncated>")
				}
				subUnc = true
				break
			}
			nv, ch, unc := n.norm(rv.Index(i).Interface(), depth+1)
			if unc {
				subUnc = true
			}
			if ch && out == nil {
				allocCap := min(rv.Len(), i+1+n.remaining())
				out = make([]any, i, allocCap)
				for j := 0; j < i; j++ {
					out[j] = rv.Index(j).Interface()
				}
			}
			if out != nil {
				out = append(out, nv)
			}
		}
		var res any = v
		resChanged := false
		if out != nil {
			res = out
			resChanged = true
		}
		if !subUnc {
			n.memo[key] = normMemoEntry{val: res, changed: resChanged}
		}
		return res, resChanged, subUnc

	case reflect.Map:
		if rv.IsNil() || rv.Len() == 0 {
			return v, false, false
		}
		key := visitKey{typ: rv.Type(), kind: reflect.Map, ptr: rv.Pointer()}
		if _, seen := n.visiting[key]; seen {
			return "<cycle>", true, true
		}
		if cached, ok := n.memo[key]; ok {
			return cached.val, cached.changed, false
		}
		if n.remaining() == 0 {
			return "<truncated>", true, true
		}
		n.visiting[key] = struct{}{}
		defer delete(n.visiting, key)

		keyIsString := rv.Type().Key().Kind() == reflect.String
		var outStr map[string]any
		var outAny map[any]any
		subUnc := false
		seenEntries := 0
		iter := rv.MapRange()
		for iter.Next() {
			if n.remaining() == 0 {
				return "<truncated>", true, true
			}
			nv, ch, unc := n.norm(iter.Value().Interface(), depth+1)
			if unc {
				subUnc = true
			}
			if ch && outStr == nil && outAny == nil {
				if rv.Len() > seenEntries+1+n.remaining() {
					return "<truncated>", true, true
				}
				if keyIsString {
					outStr = make(map[string]any, rv.Len())
					it2 := rv.MapRange()
					for it2.Next() {
						outStr[it2.Key().String()] = it2.Value().Interface()
					}
				} else {
					outAny = make(map[any]any, rv.Len())
					it2 := rv.MapRange()
					for it2.Next() {
						outAny[it2.Key().Interface()] = it2.Value().Interface()
					}
				}
			}
			if outStr != nil {
				outStr[iter.Key().String()] = nv
			} else if outAny != nil {
				outAny[iter.Key().Interface()] = nv
			}
			seenEntries++
		}
		var res any = v
		resChanged := false
		if outStr != nil {
			res = outStr
			resChanged = true
		} else if outAny != nil {
			res = outAny
			resChanged = true
		}
		if !subUnc {
			n.memo[key] = normMemoEntry{val: res, changed: resChanged}
		}
		return res, resChanged, subUnc

	default:
		return v, false, false
	}
}

// normalizeJSONNumbersMap returns a copy-on-write normalized map (never mutating m).
func normalizeJSONNumbersMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	st := newNormState()
	res, changed, _ := st.norm(m, 0)
	if changed {
		if out, ok := res.(map[string]any); ok {
			return out
		}
		return map[string]any{"__truncated__": true}
	}
	return m
}
