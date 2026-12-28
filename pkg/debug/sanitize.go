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

type visitKey struct {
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
		key := visitKey{kind: reflect.Map, ptr: rv.Pointer()}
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
			key = visitKey{kind: reflect.Slice, ptr: rv.Pointer(), len: rv.Len()}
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
	key := visitKey{kind: reflect.Map, ptr: ptr}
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
	key := visitKey{kind: reflect.Slice, ptr: ptr, len: len(s)}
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
	if v == nil || depth > maxCloneInputDepth {
		return v
	}
	if !c.step() {
		return "<truncated>"
	}
	switch x := v.(type) {
	case bool, string, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return x
	case json.Number:
		return normalizeJSONNumber(x)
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
	case map[string]string:
		if x == nil {
			return nil
		}
		key := visitKey{kind: reflect.Map, ptr: reflect.ValueOf(x).Pointer()}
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
		key := visitKey{kind: reflect.Map, ptr: reflect.ValueOf(x).Pointer()}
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
		key := visitKey{kind: reflect.Slice, ptr: reflect.ValueOf(x).Pointer(), len: len(x)}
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

	// Reflect fallback for any other typed slice/map so caller memory is never aliased.
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice:
		if rv.IsNil() {
			return v
		}
		if rv.Len() == 0 {
			return reflect.MakeSlice(rv.Type(), 0, 0).Interface()
		}
		key := visitKey{kind: reflect.Slice, ptr: rv.Pointer(), len: rv.Len()}
		if _, seen := c.visiting[key]; seen {
			return "<cycle>"
		}
		if cached, ok := c.memo[key]; ok {
			return cached
		}
		c.visiting[key] = struct{}{}
		defer delete(c.visiting, key)
		out := reflect.MakeSlice(rv.Type(), rv.Len(), rv.Len())
		for i := 0; i < rv.Len(); i++ {
			elem := c.clone(rv.Index(i).Interface(), depth+1)
			if elem != nil {
				ev := reflect.ValueOf(elem)
				if ev.Type().AssignableTo(rv.Type().Elem()) {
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
		key := visitKey{kind: reflect.Map, ptr: rv.Pointer()}
		if _, seen := c.visiting[key]; seen {
			return "<cycle>"
		}
		if cached, ok := c.memo[key]; ok {
			return cached
		}
		c.visiting[key] = struct{}{}
		defer delete(c.visiting, key)
		out := reflect.MakeMapWithSize(rv.Type(), rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			val := c.clone(iter.Value().Interface(), depth+1)
			if val == nil {
				out.SetMapIndex(iter.Key(), reflect.Zero(rv.Type().Elem()))
				continue
			}
			ev := reflect.ValueOf(val)
			if ev.Type().AssignableTo(rv.Type().Elem()) {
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

// normalizeJSONNumbersValue returns a copy-on-write normalized view of v where
// any json.Number values are converted to int64 (when exact) or float64. It
// NEVER mutates caller-owned maps or slices in place, making it safe to call
// concurrently on shared immutable inputs.
func normalizeJSONNumbersValue(v any) any {
	switch v.(type) {
	case json.Number:
		return normalizeJSONNumber(v.(json.Number))
	case map[string]any, []any:
		visiting := make(map[visitKey]struct{}, 8)
		out, _ := normalizeJSONNumbersCOW(v, 0, visiting)
		return out
	default:
		return v
	}
}

func normalizeJSONNumbersCOW(v any, depth int, visiting map[visitKey]struct{}) (any, bool) {
	if depth > maxCloneInputDepth {
		return v, false
	}
	switch x := v.(type) {
	case json.Number:
		return normalizeJSONNumber(x), true
	case map[string]any:
		if x == nil {
			return nil, false
		}
		key := visitKey{kind: reflect.Map, ptr: reflect.ValueOf(x).Pointer()}
		if _, seen := visiting[key]; seen {
			return x, false
		}
		visiting[key] = struct{}{}
		defer delete(visiting, key)

		var out map[string]any
		for k, val := range x {
			nv, changed := normalizeJSONNumbersCOW(val, depth+1, visiting)
			if changed && out == nil {
				out = make(map[string]any, len(x))
				for k2, v2 := range x {
					out[k2] = v2
				}
			}
			if out != nil {
				out[k] = nv
			}
		}
		if out != nil {
			return out, true
		}
		return x, false
	case []any:
		if len(x) == 0 {
			return x, false
		}
		key := visitKey{kind: reflect.Slice, ptr: reflect.ValueOf(x).Pointer(), len: len(x)}
		if _, seen := visiting[key]; seen {
			return x, false
		}
		visiting[key] = struct{}{}
		defer delete(visiting, key)

		var out []any
		for i, val := range x {
			nv, changed := normalizeJSONNumbersCOW(val, depth+1, visiting)
			if changed && out == nil {
				out = make([]any, len(x))
				copy(out, x)
			}
			if out != nil {
				out[i] = nv
			}
		}
		if out != nil {
			return out, true
		}
		return x, false
	default:
		return v, false
	}
}

// normalizeJSONNumbersMap returns a copy-on-write normalized map (never mutating m).
func normalizeJSONNumbersMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	visiting := make(map[visitKey]struct{}, 8)
	res, changed := normalizeJSONNumbersCOW(m, 0, visiting)
	if changed {
		if out, ok := res.(map[string]any); ok {
			return out
		}
	}
	return m
}
