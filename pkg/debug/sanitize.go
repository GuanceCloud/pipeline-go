// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

package debug

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"sort"
)

const (
	maxDebugSanitizeDepth = 64
	maxDebugSanitizeNodes = 16_384
	maxDebugSanitizeBytes = 2 << 20 // 2 MiB cumulative serialized budget
	maxCloneInputDepth    = 64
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

// deepCloneInputMap creates an independent deep copy of a caller's input map
// WITHOUT truncating keys or injecting synthetic "__truncated__" keys, while
// remaining cycle-safe and depth-bounded.
func deepCloneInputMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	visiting := make(map[visitKey]struct{}, 8)
	res := deepCloneInputValue(m, 0, visiting)
	if out, ok := res.(map[string]any); ok {
		return out
	}
	return map[string]any{}
}

func deepCloneInputValue(v any, depth int, visiting map[visitKey]struct{}) any {
	if v == nil || depth > maxCloneInputDepth {
		return v
	}
	switch x := v.(type) {
	case bool, string, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return x
	case json.Number:
		return normalizeJSONNumber(x)
	case []byte:
		cp := make([]byte, len(x))
		copy(cp, x)
		return cp
	case map[string]any:
		if x == nil {
			return nil
		}
		key := visitKey{kind: reflect.Map, ptr: reflect.ValueOf(x).Pointer()}
		if _, seen := visiting[key]; seen {
			return "<cycle>"
		}
		visiting[key] = struct{}{}
		defer delete(visiting, key)
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = deepCloneInputValue(val, depth+1, visiting)
		}
		return out
	case []any:
		if x == nil {
			return nil
		}
		if len(x) == 0 {
			return []any{}
		}
		key := visitKey{kind: reflect.Slice, ptr: reflect.ValueOf(x).Pointer(), len: len(x)}
		if _, seen := visiting[key]; seen {
			return "<cycle>"
		}
		visiting[key] = struct{}{}
		defer delete(visiting, key)
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = deepCloneInputValue(val, depth+1, visiting)
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(x))
		for k, val := range x {
			out[k] = val
		}
		return out
	case []string:
		out := make([]string, len(x))
		copy(out, x)
		return out
	default:
		return v
	}
}

// decodeJSONPreserveInts decodes JSON using json.Decoder.UseNumber() so integer
// values inside dynamic map[string]any / []any fields are preserved as int64
// instead of being coerced to float64.
func decodeJSONPreserveInts(body []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	return dec.Decode(dst)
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

func normalizeJSONNumbersValue(v any) any {
	switch x := v.(type) {
	case json.Number:
		return normalizeJSONNumber(x)
	case map[string]any, []any:
		visiting := make(map[visitKey]struct{}, 8)
		return normalizeJSONNumbersRec(v, 0, visiting)
	default:
		return v
	}
}

func normalizeJSONNumbersRec(v any, depth int, visiting map[visitKey]struct{}) any {
	if depth > maxCloneInputDepth {
		return v
	}
	switch x := v.(type) {
	case json.Number:
		return normalizeJSONNumber(x)
	case map[string]any:
		if x == nil {
			return nil
		}
		key := visitKey{kind: reflect.Map, ptr: reflect.ValueOf(x).Pointer()}
		if _, seen := visiting[key]; seen {
			return x
		}
		visiting[key] = struct{}{}
		defer delete(visiting, key)
		for k, val := range x {
			x[k] = normalizeJSONNumbersRec(val, depth+1, visiting)
		}
		return x
	case []any:
		if len(x) == 0 {
			return x
		}
		key := visitKey{kind: reflect.Slice, ptr: reflect.ValueOf(x).Pointer(), len: len(x)}
		if _, seen := visiting[key]; seen {
			return x
		}
		visiting[key] = struct{}{}
		defer delete(visiting, key)
		for i, val := range x {
			x[i] = normalizeJSONNumbersRec(val, depth+1, visiting)
		}
		return x
	default:
		return v
	}
}

func normalizeJSONNumbersMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	visiting := make(map[visitKey]struct{}, 8)
	_ = normalizeJSONNumbersRec(m, 0, visiting)
	return m
}
