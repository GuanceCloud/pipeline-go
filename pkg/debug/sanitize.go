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
	maxCloneInputNodes    = 1 << 20 // 1M nodes cumulative clone guard against DAG bombs
)

var (
	typeMapStringAny    = reflect.TypeOf((map[string]any)(nil))
	typeSliceAny        = reflect.TypeOf(([]any)(nil))
	typeMapStringString = reflect.TypeOf((map[string]string)(nil))
	typeJSONNumber      = reflect.TypeOf(json.Number(""))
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
	if v == nil {
		b.consume(4)
		return nil
	}
	if depth > b.maxDepth {
		b.consume(12)
		return "<max-depth>"
	}
	if b.nodes >= b.maxNodes || b.bytes >= b.maxBytes {
		return "<truncated>"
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
	c.nodes++
	return c.nodes <= maxCloneInputNodes
}

// deepCloneInputMap creates an independent deep copy of a caller's input map
// WITHOUT truncating normal keys or injecting synthetic "__truncated__" keys,
// while remaining cycle-safe, depth-bounded, DAG-memoized, and cloning typed
// slices/maps so caller memory is never aliased or mutated.
func deepCloneInputMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	st := newCloneState()
	res := st.clone(m, 0)
	if out, ok := res.(map[string]any); ok {
		return out
	}
	return map[string]any{}
}

func (c *cloneState) clone(v any, depth int) any {
	if v == nil {
		return nil
	}
	switch x := v.(type) {
	case bool, string, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		if !c.step() {
			return "<truncated>"
		}
		return x
	case json.Number:
		if !c.step() {
			return "<truncated>"
		}
		return normalizeJSONNumber(x)
	}
	if depth > maxCloneInputDepth {
		return "<max-depth>"
	}
	if !c.step() {
		return "<truncated>"
	}
	switch x := v.(type) {
	case []byte:
		if x == nil {
			return nil
		}
		cp := make([]byte, len(x))
		copy(cp, x)
		return cp
	case []string:
		if x == nil {
			return nil
		}
		cp := make([]string, len(x))
		copy(cp, x)
		return cp
	case []int:
		if x == nil {
			return nil
		}
		cp := make([]int, len(x))
		copy(cp, x)
		return cp
	case []int64:
		if x == nil {
			return nil
		}
		cp := make([]int64, len(x))
		copy(cp, x)
		return cp
	case []int32:
		if x == nil {
			return nil
		}
		cp := make([]int32, len(x))
		copy(cp, x)
		return cp
	case []uint64:
		if x == nil {
			return nil
		}
		cp := make([]uint64, len(x))
		copy(cp, x)
		return cp
	case []float64:
		if x == nil {
			return nil
		}
		cp := make([]float64, len(x))
		copy(cp, x)
		return cp
	case []float32:
		if x == nil {
			return nil
		}
		cp := make([]float32, len(x))
		copy(cp, x)
		return cp
	case []bool:
		if x == nil {
			return nil
		}
		cp := make([]bool, len(x))
		copy(cp, x)
		return cp
	case []json.Number:
		if x == nil {
			return nil
		}
		out := make([]any, len(x))
		for i, num := range x {
			if !c.step() {
				out[i] = "<truncated>"
				continue
			}
			out[i] = normalizeJSONNumber(num)
		}
		return out
	case map[string]json.Number:
		if x == nil {
			return nil
		}
		out := make(map[string]any, len(x))
		for k, num := range x {
			if !c.step() {
				break
			}
			out[k] = normalizeJSONNumber(num)
		}
		return out
	case map[string]string:
		if x == nil {
			return nil
		}
		key := visitKey{typ: typeMapStringString, kind: reflect.Map, ptr: reflect.ValueOf(x).Pointer()}
		if cached, ok := c.memo[key]; ok {
			return cached
		}
		out := make(map[string]string, len(x))
		for k, val := range x {
			if !c.step() {
				break
			}
			out[k] = val
		}
		c.memo[key] = out
		return out
	case map[string]any:
		if x == nil {
			return nil
		}
		key := visitKey{typ: typeMapStringAny, kind: reflect.Map, ptr: reflect.ValueOf(x).Pointer()}
		if _, seen := c.visiting[key]; seen {
			return "<cycle>"
		}
		if cached, ok := c.memo[key]; ok {
			return cached
		}
		c.visiting[key] = struct{}{}
		defer delete(c.visiting, key)
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = c.clone(val, depth+1)
		}
		c.memo[key] = out
		return out
	case []any:
		if x == nil {
			return nil
		}
		if len(x) == 0 {
			return []any{}
		}
		key := visitKey{typ: typeSliceAny, kind: reflect.Slice, ptr: reflect.ValueOf(x).Pointer(), len: len(x)}
		if _, seen := c.visiting[key]; seen {
			return "<cycle>"
		}
		if cached, ok := c.memo[key]; ok {
			return cached
		}
		c.visiting[key] = struct{}{}
		defer delete(c.visiting, key)
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = c.clone(val, depth+1)
		}
		c.memo[key] = out
		return out
	}

	// Reflect fallback for any other typed slice/map so caller memory is never aliased
	// and distinct named types never collide in c.memo.
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice:
		if rv.IsNil() {
			return v
		}
		if rv.Len() == 0 {
			return reflect.MakeSlice(rv.Type(), 0, 0).Interface()
		}
		key := visitKey{typ: rv.Type(), kind: reflect.Slice, ptr: rv.Pointer(), len: rv.Len()}
		if _, seen := c.visiting[key]; seen {
			return "<cycle>"
		}
		if cached, ok := c.memo[key]; ok {
			return cached
		}
		c.visiting[key] = struct{}{}
		defer delete(c.visiting, key)
		elemType := rv.Type().Elem()
		out := reflect.MakeSlice(rv.Type(), rv.Len(), rv.Len())
		for i := 0; i < rv.Len(); i++ {
			if elemType == typeJSONNumber {
				if !c.step() {
					break
				}
				out.Index(i).Set(rv.Index(i))
				continue
			}
			elem := c.clone(rv.Index(i).Interface(), depth+1)
			if elem != nil {
				ev := reflect.ValueOf(elem)
				if ev.Type().AssignableTo(elemType) {
					out.Index(i).Set(ev)
				}
			}
		}
		res := out.Interface()
		c.memo[key] = res
		return res

	case reflect.Map:
		if rv.IsNil() {
			return v
		}
		key := visitKey{typ: rv.Type(), kind: reflect.Map, ptr: rv.Pointer()}
		if _, seen := c.visiting[key]; seen {
			return "<cycle>"
		}
		if cached, ok := c.memo[key]; ok {
			return cached
		}
		c.visiting[key] = struct{}{}
		defer delete(c.visiting, key)
		elemType := rv.Type().Elem()
		out := reflect.MakeMapWithSize(rv.Type(), rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			if elemType == typeJSONNumber {
				if !c.step() {
					break
				}
				out.SetMapIndex(iter.Key(), iter.Value())
				continue
			}
			val := c.clone(iter.Value().Interface(), depth+1)
			if val == nil {
				out.SetMapIndex(iter.Key(), reflect.Zero(elemType))
				continue
			}
			ev := reflect.ValueOf(val)
			if ev.Type().AssignableTo(elemType) {
				out.SetMapIndex(iter.Key(), ev)
			}
		}
		res := out.Interface()
		c.memo[key] = res
		return res

	default:
		return v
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
	n.nodes++
	return n.nodes <= maxCloneInputNodes
}

// normalizeJSONNumbersValue returns a copy-on-write normalized view of v where
// any json.Number values are converted to int64 (when exact) or float64. It
// NEVER mutates caller-owned maps or slices in place, memoizes shared DAGs in
// O(V+E), enforces cumulative node/depth bounds, and breaks cyclic back-edges
// cleanly with "<cycle>" without aliasing original containers.
func normalizeJSONNumbersValue(v any) any {
	switch x := v.(type) {
	case json.Number:
		return normalizeJSONNumber(x)
	case map[string]any, []any, []json.Number, map[string]json.Number:
		st := newNormState()
		out, _, _ := st.norm(v, 0)
		return out
	default:
		return v
	}
}

func (n *normState) norm(v any, depth int) (val any, changed bool, sawCycle bool) {
	if v == nil {
		return nil, false, false
	}
	switch x := v.(type) {
	case bool, string, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		if !n.step() {
			return "<truncated>", true, false
		}
		return x, false, false
	case json.Number:
		if !n.step() {
			return "<truncated>", true, false
		}
		return normalizeJSONNumber(x), true, false
	}
	if depth > maxCloneInputDepth {
		return "<max-depth>", true, false
	}
	if !n.step() {
		return "<truncated>", true, false
	}

	switch x := v.(type) {
	case []json.Number:
		if x == nil {
			return nil, false, false
		}
		out := make([]any, len(x))
		for i, num := range x {
			if !n.step() {
				out[i] = "<truncated>"
				continue
			}
			out[i] = normalizeJSONNumber(num)
		}
		return out, true, false

	case map[string]json.Number:
		if x == nil {
			return nil, false, false
		}
		out := make(map[string]any, len(x))
		for k, num := range x {
			if !n.step() {
				break
			}
			out[k] = normalizeJSONNumber(num)
		}
		return out, true, false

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
		n.visiting[key] = struct{}{}
		defer delete(n.visiting, key)

		var out map[string]any
		subCycle := false
		for k, elem := range x {
			nv, ch, cyc := n.norm(elem, depth+1)
			if cyc {
				subCycle = true
			}
			if ch && out == nil {
				out = make(map[string]any, len(x))
				for k2, v2 := range x {
					out[k2] = v2
				}
			}
			if out != nil {
				out[k] = nv
			}
		}
		var res any = x
		resChanged := false
		if out != nil {
			res = out
			resChanged = true
		}
		if !subCycle {
			n.memo[key] = normMemoEntry{val: res, changed: resChanged}
		}
		return res, resChanged, subCycle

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
		n.visiting[key] = struct{}{}
		defer delete(n.visiting, key)

		var out []any
		subCycle := false
		for i, elem := range x {
			nv, ch, cyc := n.norm(elem, depth+1)
			if cyc {
				subCycle = true
			}
			if ch && out == nil {
				out = make([]any, len(x))
				copy(out, x)
			}
			if out != nil {
				out[i] = nv
			}
		}
		var res any = x
		resChanged := false
		if out != nil {
			res = out
			resChanged = true
		}
		if !subCycle {
			n.memo[key] = normMemoEntry{val: res, changed: resChanged}
		}
		return res, resChanged, subCycle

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
	}
	return m
}
