// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package funcs

import (
	"cmp"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"sync"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/GuanceCloud/platypus/pkg/vm"
)

const (
	maxVMMarshalJSONDepth      = 1000
	maxPooledVMMarshalBufBytes = 64 << 10
	maxPooledVMMarshalKVs      = 512
	maxPooledParseVals         = 2048
	maxPooledParseKVs          = 1024
	maxPooledParseStrBuf       = 64 << 10
)

type vmMarshalState struct {
	buf []byte
	kvs []vmJSONKV
}

var vmMarshalStatePool = sync.Pool{
	New: func() any {
		return &vmMarshalState{
			buf: make([]byte, 0, 512),
			kvs: make([]vmJSONKV, 0, 32),
		}
	},
}

type vmJSONParseScratch struct {
	vals   []vm.Value
	kvs    []vmJSONKV
	strBuf []byte
}

var vmJSONParseScratchPool = sync.Pool{
	New: func() any {
		return &vmJSONParseScratch{
			vals:   make([]vm.Value, 0, 32),
			kvs:    make([]vmJSONKV, 0, 32),
			strBuf: make([]byte, 0, 256),
		}
	},
}

var (
	errVMJSONCycle       = errors.New("json: cyclic data structure")
	errVMJSONDepth       = errors.New("json: max nesting depth exceeded")
	errVMJSONUnsupported = errors.New("json: unsupported float value")
)

// parseStrictJSONToVM parses and validates an RFC-8259 JSON document directly
// into VM ObjectStore values in a single pass while enforcing maxDepth.
// Returns (val, depthExceeded, ok).
func parseStrictJSONToVM(store *vm.ObjectStore, s string, maxDepth int) (vm.Value, bool, bool) {
	val, _, depthExceeded, ok := parseStrictJSONToVMWithDepth(store, s, maxDepth)
	return val, depthExceeded, ok
}

// parseStrictJSONToVMWithDepth behaves identically to parseStrictJSONToVM and
// additionally returns the exact maximum JSON container nesting depth observed
// so callers can populate PointView.CacheJSONDepth without rescanning s.
func parseStrictJSONToVMWithDepth(store *vm.ObjectStore, s string, maxDepth int) (vm.Value, int, bool, bool) {
	sc := vmJSONParseScratchPool.Get().(*vmJSONParseScratch)
	sc.vals = sc.vals[:0]
	sc.kvs = sc.kvs[:0]
	sc.strBuf = sc.strBuf[:0]
	maxSeen := 0
	val, nextI, depthExceeded, ok := parseStrictJSONVal(store, sc, s, 0, 0, maxDepth, &maxSeen)
	// Always clear residual scratch entries on error paths so input substrings are never retained.
	if len(sc.vals) > 0 {
		clear(sc.vals)
		sc.vals = sc.vals[:0]
	}
	if len(sc.kvs) > 0 {
		clear(sc.kvs)
		sc.kvs = sc.kvs[:0]
	}
	if cap(sc.strBuf) > maxPooledParseStrBuf {
		sc.strBuf = make([]byte, 0, 256)
	} else {
		sc.strBuf = sc.strBuf[:0]
	}
	if cap(sc.vals) <= maxPooledParseVals && cap(sc.kvs) <= maxPooledParseKVs {
		vmJSONParseScratchPool.Put(sc)
	}
	if depthExceeded {
		return vm.NilValue(), maxSeen, true, false
	}
	if !ok {
		return vm.NilValue(), maxSeen, false, false
	}
	nextI = skipJSONWS(s, nextI)
	if nextI != len(s) {
		return vm.NilValue(), maxSeen, false, false
	}
	return val, maxSeen, false, true
}

func parseStrictJSONVal(store *vm.ObjectStore, sc *vmJSONParseScratch, s string, i, depth, maxDepth int, maxSeen *int) (vm.Value, int, bool, bool) {
	i = skipJSONWS(s, i)
	if i >= len(s) {
		return vm.NilValue(), i, false, false
	}
	switch s[i] {
	case '{':
		nextDepth := depth + 1
		if nextDepth > maxDepth {
			return vm.NilValue(), i, true, false
		}
		if nextDepth > *maxSeen {
			*maxSeen = nextDepth
		}
		i = skipJSONWS(s, i+1)
		if i >= len(s) {
			return vm.NilValue(), i, false, false
		}
		if s[i] == '}' {
			ref := store.AllocSmallMap(0)
			return vm.MapRefValue(ref), i + 1, false, true
		}
		base := len(sc.kvs)
		for {
			if i >= len(s) || s[i] != '"' {
				clear(sc.kvs[base:])
				sc.kvs = sc.kvs[:base]
				return vm.NilValue(), i, false, false
			}
			key, kEnd, ok := parseStrictJSONString(sc, s, i)
			if !ok {
				clear(sc.kvs[base:])
				sc.kvs = sc.kvs[:base]
				return vm.NilValue(), kEnd, false, false
			}
			i = skipJSONWS(s, kEnd)
			if i >= len(s) || s[i] != ':' {
				clear(sc.kvs[base:])
				sc.kvs = sc.kvs[:base]
				return vm.NilValue(), i, false, false
			}
			val, nextI, depthExceeded, ok := parseStrictJSONVal(store, sc, s, i+1, nextDepth, maxDepth, maxSeen)
			if !ok {
				clear(sc.kvs[base:])
				sc.kvs = sc.kvs[:base]
				return vm.NilValue(), nextI, depthExceeded, false
			}
			sc.kvs = append(sc.kvs, vmJSONKV{k: key, v: val})
			i = skipJSONWS(s, nextI)
			if i >= len(s) {
				clear(sc.kvs[base:])
				sc.kvs = sc.kvs[:base]
				return vm.NilValue(), i, false, false
			}
			if s[i] == '}' {
				kvs := sc.kvs[base:]
				ref := store.AllocSmallMap(len(kvs))
				for idx := range kvs {
					store.MapSet(ref, kvs[idx].k, kvs[idx].v)
				}
				clear(kvs)
				sc.kvs = sc.kvs[:base]
				return vm.MapRefValue(ref), i + 1, false, true
			}
			if s[i] != ',' {
				clear(sc.kvs[base:])
				sc.kvs = sc.kvs[:base]
				return vm.NilValue(), i, false, false
			}
			i = skipJSONWS(s, i+1)
		}

	case '[':
		nextDepth := depth + 1
		if nextDepth > maxDepth {
			return vm.NilValue(), i, true, false
		}
		if nextDepth > *maxSeen {
			*maxSeen = nextDepth
		}
		i = skipJSONWS(s, i+1)
		if i >= len(s) {
			return vm.NilValue(), i, false, false
		}
		if s[i] == ']' {
			ref := store.PutListCopy(nil)
			return vm.ListRefValue(ref), i + 1, false, true
		}
		base := len(sc.vals)
		for {
			val, nextI, depthExceeded, ok := parseStrictJSONVal(store, sc, s, i, nextDepth, maxDepth, maxSeen)
			if !ok {
				clear(sc.vals[base:])
				sc.vals = sc.vals[:base]
				return vm.NilValue(), nextI, depthExceeded, false
			}
			sc.vals = append(sc.vals, val)
			i = skipJSONWS(s, nextI)
			if i >= len(s) {
				clear(sc.vals[base:])
				sc.vals = sc.vals[:base]
				return vm.NilValue(), i, false, false
			}
			if s[i] == ']' {
				elems := sc.vals[base:]
				ref := store.PutListCopy(elems)
				clear(elems)
				sc.vals = sc.vals[:base]
				return vm.ListRefValue(ref), i + 1, false, true
			}
			if s[i] != ',' {
				clear(sc.vals[base:])
				sc.vals = sc.vals[:base]
				return vm.NilValue(), i, false, false
			}
			i = skipJSONWS(s, i+1)
		}

	case '"':
		str, endI, ok := parseStrictJSONString(sc, s, i)
		if !ok {
			return vm.NilValue(), endI, false, false
		}
		return vm.StringValue(str), endI, false, true

	case 't':
		if i+4 <= len(s) && s[i:i+4] == "true" {
			return vm.BoolValue(true), i + 4, false, true
		}
		return vm.NilValue(), i, false, false

	case 'f':
		if i+5 <= len(s) && s[i:i+5] == "false" {
			return vm.BoolValue(false), i + 5, false, true
		}
		return vm.NilValue(), i, false, false

	case 'n':
		if i+4 <= len(s) && s[i:i+4] == "null" {
			return vm.NilValue(), i + 4, false, true
		}
		return vm.NilValue(), i, false, false

	default:
		return parseStrictJSONNumber(s, i)
	}
}

func parseStrictJSONString(sc *vmJSONParseScratch, s string, i int) (string, int, bool) {
	if i >= len(s) || s[i] != '"' {
		return "", i, false
	}
	i++
	start := i
	for i < len(s) {
		c := s[i]
		if c == '"' {
			return s[start:i], i + 1, true
		}
		if c == '\\' {
			return parseEscapedJSONString(sc, s, start, i)
		}
		if c < 0x20 {
			return "", i, false
		}
		if c >= utf8.RuneSelf {
			r, sz := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && sz == 1 {
				return parseEscapedJSONString(sc, s, start, i)
			}
			i += sz
			continue
		}
		i++
	}
	return "", i, false
}

func parseEscapedJSONString(sc *vmJSONParseScratch, s string, start, escIdx int) (string, int, bool) {
	buf := append(sc.strBuf[:0], s[start:escIdx]...)
	str, nextI, outBuf, ok := finishEscapedJSONString(s, escIdx, buf)
	sc.strBuf = outBuf[:0]
	return str, nextI, ok
}

func finishEscapedJSONString(s string, i int, buf []byte) (string, int, []byte, bool) {
	spanStart := i
	for i < len(s) {
		c := s[i]
		if c == '"' {
			buf = append(buf, s[spanStart:i]...)
			return string(buf), i + 1, buf, true
		}
		if c == '\\' {
			buf = append(buf, s[spanStart:i]...)
			i++
			if i >= len(s) {
				return "", i, buf, false
			}
			switch s[i] {
			case '"', '\\', '/':
				buf = append(buf, s[i])
				i++
			case 'b':
				buf = append(buf, '\b')
				i++
			case 'f':
				buf = append(buf, '\f')
				i++
			case 'n':
				buf = append(buf, '\n')
				i++
			case 'r':
				buf = append(buf, '\r')
				i++
			case 't':
				buf = append(buf, '\t')
				i++
			case 'u':
				i++
				r1, ok := parseHex4(s, i)
				if !ok {
					return "", i, buf, false
				}
				i += 4
				if utf16.IsSurrogate(r1) {
					if r1 >= 0xD800 && r1 <= 0xDBFF && i+6 <= len(s) && s[i] == '\\' && s[i+1] == 'u' {
						if r2, ok2 := parseHex4(s, i+2); ok2 && r2 >= 0xDC00 && r2 <= 0xDFFF {
							buf = utf8.AppendRune(buf, utf16.DecodeRune(r1, r2))
							i += 6
							spanStart = i
							continue
						}
					}
					buf = utf8.AppendRune(buf, utf8.RuneError)
				} else {
					buf = utf8.AppendRune(buf, r1)
				}
			default:
				return "", i, buf, false
			}
			spanStart = i
			continue
		}
		if c < 0x20 {
			return "", i, buf, false
		}
		if c >= utf8.RuneSelf {
			r, sz := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && sz == 1 {
				buf = append(buf, s[spanStart:i]...)
				buf = utf8.AppendRune(buf, utf8.RuneError)
				i++
				spanStart = i
				continue
			}
			i += sz
			continue
		}
		i++
	}
	return "", i, buf, false
}

func parseHex4(s string, i int) (rune, bool) {
	if i+4 > len(s) {
		return 0, false
	}
	var r rune
	for j := 0; j < 4; j++ {
		c := s[i+j]
		var d rune
		switch {
		case c >= '0' && c <= '9':
			d = rune(c - '0')
		case c >= 'a' && c <= 'f':
			d = rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = rune(c-'A') + 10
		default:
			return 0, false
		}
		r = (r << 4) | d
	}
	return r, true
}

func parseStrictJSONNumber(s string, i int) (vm.Value, int, bool, bool) {
	start := i
	neg := false
	if i < len(s) && s[i] == '-' {
		neg = true
		i++
	}
	if i >= len(s) {
		return vm.NilValue(), start, false, false
	}

	var intAcc uint64
	digits := 0
	if s[i] == '0' {
		i++
		digits = 1
		if i < len(s) && s[i] >= '0' && s[i] <= '9' {
			return vm.NilValue(), i, false, false
		}
	} else if s[i] >= '1' && s[i] <= '9' {
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			if digits < 16 {
				intAcc = intAcc*10 + uint64(s[i]-'0')
			}
			digits++
			i++
		}
	} else {
		return vm.NilValue(), start, false, false
	}

	isFloat := false
	if i < len(s) && s[i] == '.' {
		isFloat = true
		i++
		fracStart := i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if i == fracStart {
			return vm.NilValue(), i, false, false
		}
	}

	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		isFloat = true
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		expStart := i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if i == expStart {
			return vm.NilValue(), i, false, false
		}
	}

	if !isFloat && digits <= 15 && !(neg && intAcc == 0) {
		f := float64(intAcc)
		if neg {
			f = -f
		}
		return vm.FloatValue(f), i, false, true
	}

	f, err := strconv.ParseFloat(s[start:i], 64)
	if err != nil {
		return vm.NilValue(), i, false, false
	}
	return vm.FloatValue(f), i, false, true
}

type vmJSONObjKey struct {
	kind vm.Kind
	ref  uint32
}

type vmJSONKV struct {
	k string
	v vm.Value
}

// vmMarshalJSON encodes a VM Value (including nested maps/lists in ObjectStore)
// directly to JSON matching Go encoding/json semantics (sorted map keys, HTML
// escaping, ES6 float formatting, cycle & depth checks) without intermediate
// ObjectStore.ToAny Go map/slice allocations.
func vmMarshalJSON(store *vm.ObjectStore, val vm.Value) (string, error) {
	st := vmMarshalStatePool.Get().(*vmMarshalState)
	st.buf = st.buf[:0]
	st.kvs = st.kvs[:0]

	var seenBuf [16]vmJSONObjKey
	err := appendVMJSON(st, store, val, 0, seenBuf[:0], nil)
	var out string
	if err == nil {
		out = string(st.buf)
	}

	if cap(st.buf) > maxPooledVMMarshalBufBytes {
		st.buf = make([]byte, 0, 512)
	} else {
		st.buf = st.buf[:0]
	}
	if cap(st.kvs) > maxPooledVMMarshalKVs {
		st.kvs = make([]vmJSONKV, 0, 32)
	} else {
		if len(st.kvs) > 0 {
			clear(st.kvs)
		}
		st.kvs = st.kvs[:0]
	}
	vmMarshalStatePool.Put(st)
	if err != nil {
		return "", err
	}
	return out, nil
}

func appendVMJSON(
	st *vmMarshalState,
	store *vm.ObjectStore,
	val vm.Value,
	depth int,
	seenStack []vmJSONObjKey,
	seenMap map[vmJSONObjKey]struct{},
) error {
	switch val.Kind {
	case vm.KindNil, vm.KindUnbound, vm.KindVoid:
		st.buf = append(st.buf, "null"...)
		return nil
	case vm.KindBool:
		if val.Bool() {
			st.buf = append(st.buf, "true"...)
		} else {
			st.buf = append(st.buf, "false"...)
		}
		return nil
	case vm.KindInt:
		st.buf = strconv.AppendInt(st.buf, val.Int(), 10)
		return nil
	case vm.KindFloat:
		var err error
		st.buf, err = appendJSONFloat(st.buf, val.Float())
		return err
	case vm.KindString:
		st.buf = appendJSONString(st.buf, val.Str)
		return nil
	case vm.KindList:
		if depth >= maxVMMarshalJSONDepth {
			return errVMJSONDepth
		}
		key := vmJSONObjKey{kind: vm.KindList, ref: val.Ref}
		if vmJSONHasSeen(key, seenStack, seenMap) {
			return errVMJSONCycle
		}
		nextStack, nextMap := vmJSONPushSeen(key, seenStack, seenMap)
		if nextMap != nil {
			defer delete(nextMap, key)
		}
		list, ok := store.ListReadOnly(val)
		if !ok || len(list) == 0 {
			st.buf = append(st.buf, "[]"...)
			return nil
		}
		st.buf = append(st.buf, '[')
		for i := range list {
			if i > 0 {
				st.buf = append(st.buf, ',')
			}
			if err := appendVMJSON(st, store, list[i], depth+1, nextStack, nextMap); err != nil {
				return err
			}
		}
		st.buf = append(st.buf, ']')
		return nil

	case vm.KindMap:
		if depth >= maxVMMarshalJSONDepth {
			return errVMJSONDepth
		}
		key := vmJSONObjKey{kind: vm.KindMap, ref: val.Ref}
		if vmJSONHasSeen(key, seenStack, seenMap) {
			return errVMJSONCycle
		}
		nextStack, nextMap := vmJSONPushSeen(key, seenStack, seenMap)
		if nextMap != nil {
			defer delete(nextMap, key)
		}
		n, ok := store.MapLen(val.Ref)
		if !ok || n == 0 {
			st.buf = append(st.buf, "{}"...)
			return nil
		}
		base := len(st.kvs)
		if cap(st.kvs)-base < n {
			newCap := cap(st.kvs) * 2
			if newCap < base+n {
				newCap = base + n
			}
			grown := make([]vmJSONKV, base, newCap)
			copy(grown, st.kvs)
			st.kvs = grown
		}
		store.MapRange(val.Ref, func(k string, elem vm.Value) bool {
			st.kvs = append(st.kvs, vmJSONKV{k: k, v: elem})
			return true
		})
		end := len(st.kvs)
		if end-base > 1 {
			sortVMJSONKVs(st.kvs[base:end])
		}
		st.buf = append(st.buf, '{')
		for i := base; i < end; i++ {
			if i > base {
				st.buf = append(st.buf, ',')
			}
			st.buf = appendJSONString(st.buf, st.kvs[i].k)
			st.buf = append(st.buf, ':')
			if err := appendVMJSON(st, store, st.kvs[i].v, depth+1, nextStack, nextMap); err != nil {
				clear(st.kvs[base:])
				st.kvs = st.kvs[:base]
				return err
			}
		}
		clear(st.kvs[base:])
		st.kvs = st.kvs[:base]
		st.buf = append(st.buf, '}')
		return nil

	case vm.KindExternal:
		raw, ok := store.GetExternal(val.Ref)
		if !ok {
			st.buf = append(st.buf, "null"...)
			return nil
		}
		b, err := json.Marshal(raw)
		if err != nil {
			return err
		}
		st.buf = append(st.buf, b...)
		return nil

	default:
		st.buf = append(st.buf, "null"...)
		return nil
	}
}

func vmJSONHasSeen(key vmJSONObjKey, seenStack []vmJSONObjKey, seenMap map[vmJSONObjKey]struct{}) bool {
	if seenMap != nil {
		_, ok := seenMap[key]
		return ok
	}
	for _, k := range seenStack {
		if k == key {
			return true
		}
	}
	return false
}

func vmJSONPushSeen(key vmJSONObjKey, seenStack []vmJSONObjKey, seenMap map[vmJSONObjKey]struct{}) ([]vmJSONObjKey, map[vmJSONObjKey]struct{}) {
	if seenMap != nil {
		seenMap[key] = struct{}{}
		return seenStack, seenMap
	}
	if len(seenStack) < cap(seenStack) {
		return append(seenStack, key), nil
	}
	m := make(map[vmJSONObjKey]struct{}, len(seenStack)+8)
	for _, k := range seenStack {
		m[k] = struct{}{}
	}
	m[key] = struct{}{}
	return seenStack, m
}

func sortVMJSONKVs(kvs []vmJSONKV) {
	if len(kvs) <= 16 {
		// Insertion sort avoids interface/closure boxing for small maps.
		for i := 1; i < len(kvs); i++ {
			cur := kvs[i]
			j := i - 1
			for j >= 0 && kvs[j].k > cur.k {
				kvs[j+1] = kvs[j]
				j--
			}
			kvs[j+1] = cur
		}
		return
	}
	slices.SortFunc(kvs, func(a, b vmJSONKV) int {
		return cmp.Compare(a.k, b.k)
	})
}

func appendJSONFloat(dst []byte, f float64) ([]byte, error) {
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return nil, errVMJSONUnsupported
	}
	abs := math.Abs(f)
	fmtChar := byte('f')
	if abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		fmtChar = 'e'
	}
	dst = strconv.AppendFloat(dst, f, fmtChar, -1, 64)
	if fmtChar == 'e' {
		// Match encoding/json: trim leading '0' from 2-digit negative exponents (e.g. e-07 -> e-7).
		n := len(dst)
		if n >= 4 && dst[n-4] == 'e' && dst[n-3] == '-' && dst[n-2] == '0' {
			dst[n-2] = dst[n-1]
			dst = dst[:n-1]
		}
	}
	return dst, nil
}

const jsonHexDigits = "0123456789abcdef"

// appendJSONString appends s as a JSON string literal matching Go encoding/json
// escaping (including HTML-safe <, >, & and U+2028/U+2029).
func appendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b >= 0x20 && b != '"' && b != '\\' && b != '<' && b != '>' && b != '&' {
				i++
				continue
			}
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			switch b {
			case '\\', '"':
				dst = append(dst, '\\', b)
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', jsonHexDigits[b>>4], jsonHexDigits[b&0x0f])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			dst = append(dst, `\ufffd`...)
			i++
			start = i
			continue
		}
		if r == '\u2028' || r == '\u2029' {
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			dst = append(dst, `\u202`...)
			dst = append(dst, jsonHexDigits[r&0x0f])
			i += size
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		dst = append(dst, s[start:]...)
	}
	return append(dst, '"')
}
