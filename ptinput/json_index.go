// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package ptinput

import (
	"unicode/utf16"
	"unicode/utf8"
)

// JSONValueKind classifies a raw JSON value span stored in JSONDocIndex.
type JSONValueKind uint8

const (
	JSONKindNull JSONValueKind = iota
	JSONKindFalse
	JSONKindTrue
	JSONKindNumber
	JSONKindString
	JSONKindStringEscaped
	JSONKindObject
	JSONKindArray
)

const (
	maxPooledJSONIdxNodes     = 256
	maxPooledJSONIdxEntries   = 2048
	maxPooledJSONIdxBuckets   = 4096
	maxPooledJSONIdxArraySpan = 256
	jsonIdxLinearThreshold    = 16
	jsonIdxHashInitBuckets    = 32
)

type jsonIdxEntry struct {
	key      string
	valStart uint32
	valEnd   uint32
	valKind  JSONValueKind
	child    int32 // child node index or -1
	next     int32 // intrusive list link within the owning object node
	hashNext int32 // intrusive hash-bucket chain link within the owning object node
}

type jsonIdxSpan struct {
	valStart uint32
	valEnd   uint32
	valKind  JSONValueKind
	child    int32
}

type jsonIdxNode struct {
	isArray  bool
	scanned  bool
	scanPos  uint32
	endPos   uint32
	head     int32
	count    int32
	hashOff  int32 // offset in JSONDocIndex.buckets, or -1 in linear mode
	hashMask int32
	elems    []jsonIdxSpan
}

// JSONDocIndex is a pooled, incremental, on-demand structural index over a
// single JSON document string for plain dotted/indexed path lookups.
//
// Each object or array node pauses scanning as soon as the requested key/index
// is found and resumes from its saved offset on subsequent queries, so every
// byte of doc is scanned at most once across any number of queries (and 1-query
// scripts do no extra work past the target key). Objects with >16 keys promote
// into a pooled open-chained hash table for O(1) hits and misses.
//
// Any non-strict/malformed JSON or gjson DSL path (wildcards, pipes, queries,
// modifiers, subselectors) reports supported=false so callers invoke gjson.Get
// directly with identical semantics.
type JSONDocIndex struct {
	doc         string
	bound       bool
	unindexable bool

	nodes       []jsonIdxNode
	nodeCount   int
	entries     []jsonIdxEntry
	entryCount  int
	buckets     []int32
	bucketCount int
}

// Reset clears per-document references while retaining bounded arena capacity.
func (idx *JSONDocIndex) Reset() {
	if idx == nil {
		return
	}
	idx.resetArena()
	idx.doc = ""
	idx.bound = false
	idx.unindexable = false
}

func (idx *JSONDocIndex) resetArena() {
	if cap(idx.entries) > maxPooledJSONIdxEntries {
		idx.entries = nil
	} else if idx.entryCount > 0 {
		clear(idx.entries[:idx.entryCount])
	}
	idx.entryCount = 0

	if cap(idx.buckets) > maxPooledJSONIdxBuckets {
		idx.buckets = nil
	}
	idx.bucketCount = 0

	if cap(idx.nodes) > maxPooledJSONIdxNodes {
		idx.nodes = nil
	} else {
		for i := 0; i < idx.nodeCount; i++ {
			elems := idx.nodes[i].elems
			if cap(elems) > maxPooledJSONIdxArraySpan {
				elems = nil
			} else if len(elems) > 0 {
				elems = elems[:0]
			}
			idx.nodes[i] = jsonIdxNode{elems: elems}
		}
	}
	idx.nodeCount = 0
}

func (idx *JSONDocIndex) bind(doc string) bool {
	if idx.bound && idx.doc == doc {
		return !idx.unindexable
	}
	idx.resetArena()
	idx.doc = doc
	idx.bound = true
	idx.unindexable = false

	pos := skipIdxWS(doc, 0, len(doc))
	if pos >= len(doc) {
		idx.unindexable = true
		return false
	}
	c := doc[pos]
	if c != '{' && c != '[' {
		idx.unindexable = true
		return false
	}
	idx.allocNode(c == '[', uint32(pos+1), uint32(len(doc)))
	return true
}

func (idx *JSONDocIndex) allocNode(isArray bool, scanPos, endPos uint32) int32 {
	ni := idx.nodeCount
	if ni < len(idx.nodes) {
		elems := idx.nodes[ni].elems
		if elems != nil {
			elems = elems[:0]
		}
		idx.nodes[ni] = jsonIdxNode{
			isArray: isArray,
			scanPos: scanPos,
			endPos:  endPos,
			head:    -1,
			hashOff: -1,
			elems:   elems,
		}
	} else {
		idx.nodes = append(idx.nodes, jsonIdxNode{
			isArray: isArray,
			scanPos: scanPos,
			endPos:  endPos,
			head:    -1,
			hashOff: -1,
		})
	}
	idx.nodeCount++
	return int32(ni)
}

func (idx *JSONDocIndex) allocEntry(e jsonIdxEntry) int32 {
	ei := idx.entryCount
	if ei < len(idx.entries) {
		idx.entries[ei] = e
	} else {
		idx.entries = append(idx.entries, e)
	}
	idx.entryCount++
	return int32(ei)
}

func (idx *JSONDocIndex) allocBuckets(n int) int32 {
	off := idx.bucketCount
	need := off + n
	if need > len(idx.buckets) {
		newCap := cap(idx.buckets) * 2
		if newCap < need {
			newCap = need
		}
		if newCap < jsonIdxHashInitBuckets {
			newCap = jsonIdxHashInitBuckets
		}
		grown := make([]int32, need, newCap)
		copy(grown, idx.buckets[:off])
		idx.buckets = grown
	}
	for i := off; i < need; i++ {
		idx.buckets[i] = -1
	}
	idx.bucketCount = need
	return int32(off)
}

func fnv1aString(s string) uint32 {
	var h uint32 = 2166136261
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return h
}

func (idx *JSONDocIndex) lookupObjectIndexed(node *jsonIdxNode, key string) int32 {
	if node.hashOff >= 0 {
		b := node.hashOff + int32(fnv1aString(key)&uint32(node.hashMask))
		for ei := idx.buckets[b]; ei >= 0; ei = idx.entries[ei].hashNext {
			if idx.entries[ei].key == key {
				return ei
			}
		}
		return -1
	}
	for ei := node.head; ei >= 0; ei = idx.entries[ei].next {
		if idx.entries[ei].key == key {
			return ei
		}
	}
	return -1
}

func (idx *JSONDocIndex) rebuildObjectHash(nodeIdx int32, bucketSize int) {
	off := idx.allocBuckets(bucketSize)
	mask := int32(bucketSize - 1)
	node := &idx.nodes[nodeIdx]
	node.hashOff = off
	node.hashMask = mask
	for ei := node.head; ei >= 0; ei = idx.entries[ei].next {
		b := off + int32(fnv1aString(idx.entries[ei].key)&uint32(mask))
		idx.entries[ei].hashNext = idx.buckets[b]
		idx.buckets[b] = ei
	}
}

func (idx *JSONDocIndex) insertObjectEntry(nodeIdx int32, key string, valStart, valEnd uint32, valKind JSONValueKind) int32 {
	node := &idx.nodes[nodeIdx]
	ei := idx.allocEntry(jsonIdxEntry{
		key:      key,
		valStart: valStart,
		valEnd:   valEnd,
		valKind:  valKind,
		child:    -1,
		next:     node.head,
		hashNext: -1,
	})
	node.head = ei
	node.count++
	if node.hashOff < 0 {
		if node.count > jsonIdxLinearThreshold {
			idx.rebuildObjectHash(nodeIdx, jsonIdxHashInitBuckets)
		}
	} else {
		curBuckets := int(node.hashMask) + 1
		if int(node.count)*4 > curBuckets*3 {
			idx.rebuildObjectHash(nodeIdx, curBuckets*2)
		} else {
			b := node.hashOff + int32(fnv1aString(key)&uint32(node.hashMask))
			idx.entries[ei].hashNext = idx.buckets[b]
			idx.buckets[b] = ei
		}
	}
	return ei
}

// GetSimple resolves a gjson path against doc using the incremental index.
// When supported is false, callers should invoke tidwall/gjson.Get directly.
func (idx *JSONDocIndex) GetSimple(doc, path string) (raw string, kind JSONValueKind, found bool, supported bool) {
	if path == "" {
		return "", JSONKindNull, false, false
	}
	switch path[0] {
	case '@', '!', '[', '{':
		return "", JSONKindNull, false, false
	}

	var segBuf [16]string
	var escFlagBuf [16]bool
	segs, escFlags, ok := splitSimpleGJSONPath(path, segBuf[:0], escFlagBuf[:0])
	if !ok {
		return "", JSONKindNull, false, false
	}
	return idx.getSegments(doc, segs, escFlags)
}

// GetParts resolves pre-split literal path segments (e.g. from json()) against doc.
func (idx *JSONDocIndex) GetParts(doc string, parts []string) (raw string, kind JSONValueKind, found bool, supported bool) {
	if len(parts) == 0 {
		return "", JSONKindNull, false, false
	}
	return idx.getSegments(doc, parts, nil)
}

// GetSegments resolves pre-split gjson path segments and optional escape flags
// (produced by SplitSimpleGJSONPath) against doc without re-splitting the path.
func (idx *JSONDocIndex) GetSegments(doc string, segs []string, escFlags []bool) (raw string, kind JSONValueKind, found bool, supported bool) {
	if len(segs) == 0 {
		return "", JSONKindNull, false, false
	}
	return idx.getSegments(doc, segs, escFlags)
}

// SplitSimpleGJSONPath pre-splits a literal gjson path at compile time.
//   - simple reports whether path can be resolved by JSONDocIndex.GetSegments
//     with exact tidwall/gjson parity.
//   - noAmplify reports whether path contains no unescaped gjson amplification
//     or query operators ('|', '[', '{', '@', '#'), guaranteeing path
//     amplification validation passes whenever path and document sizes are
//     within bounds.
func SplitSimpleGJSONPath(path string) (segs []string, escFlags []bool, simple bool, noAmplify bool) {
	noAmplify = true
	for i := 0; i < len(path); i++ {
		c := path[i]
		if c == '\\' {
			i++
			continue
		}
		if c == '|' || c == '[' || c == '{' || c == '@' || c == '#' {
			noAmplify = false
			break
		}
	}
	if path == "" {
		return nil, nil, false, noAmplify
	}
	switch path[0] {
	case '@', '!', '[', '{':
		return nil, nil, false, noAmplify
	}
	segs, escFlags, ok := splitSimpleGJSONPath(path, nil, nil)
	if !ok {
		return nil, nil, false, noAmplify
	}
	hasEsc := false
	for _, e := range escFlags {
		if e {
			hasEsc = true
			break
		}
	}
	if !hasEsc {
		escFlags = nil
	}
	return segs, escFlags, true, noAmplify
}

func (idx *JSONDocIndex) getSegments(doc string, segs []string, escFlags []bool) (string, JSONValueKind, bool, bool) {
	if !idx.bind(doc) {
		return "", JSONKindNull, false, false
	}
	nodeIdx := int32(0)
	last := len(segs) - 1
	for step, seg := range segs {
		node := &idx.nodes[nodeIdx]
		if !node.isArray {
			ei, ok, valid := idx.lookupOrScanObject(nodeIdx, seg)
			if !valid {
				idx.unindexable = true
				return "", JSONKindNull, false, false
			}
			if !ok {
				return "", JSONKindNull, false, true
			}
			e := &idx.entries[ei]
			if step == last {
				return doc[e.valStart:e.valEnd], e.valKind, true, true
			}
			if e.valKind != JSONKindObject && e.valKind != JSONKindArray {
				return "", JSONKindNull, false, true
			}
			if e.child < 0 {
				child := idx.allocNode(e.valKind == JSONKindArray, e.valStart+1, e.valEnd)
				idx.entries[ei].child = child
				nodeIdx = child
			} else {
				nodeIdx = e.child
			}
		} else {
			// In tidwall/gjson, parseArrayPath does not process backslash escapes.
			if escFlags != nil && escFlags[step] {
				return "", JSONKindNull, false, false
			}
			arrIdx, isUint := parseDecimalUint(seg)
			if !isUint {
				return "", JSONKindNull, false, true
			}
			si, ok, valid := idx.lookupOrScanArray(nodeIdx, arrIdx)
			if !valid {
				idx.unindexable = true
				return "", JSONKindNull, false, false
			}
			if !ok {
				return "", JSONKindNull, false, true
			}
			sp := &idx.nodes[nodeIdx].elems[si]
			if step == last {
				return doc[sp.valStart:sp.valEnd], sp.valKind, true, true
			}
			if sp.valKind != JSONKindObject && sp.valKind != JSONKindArray {
				return "", JSONKindNull, false, true
			}
			if sp.child < 0 {
				child := idx.allocNode(sp.valKind == JSONKindArray, sp.valStart+1, sp.valEnd)
				idx.nodes[nodeIdx].elems[si].child = child
				nodeIdx = child
			} else {
				nodeIdx = sp.child
			}
		}
	}
	return "", JSONKindNull, false, true
}

func (idx *JSONDocIndex) lookupOrScanObject(nodeIdx int32, targetKey string) (int32, bool, bool) {
	node := &idx.nodes[nodeIdx]
	if ei := idx.lookupObjectIndexed(node, targetKey); ei >= 0 {
		return ei, true, true
	}
	if node.scanned {
		return -1, false, true
	}
	doc := idx.doc
	end := int(node.endPos)
	for {
		node = &idx.nodes[nodeIdx]
		pos := skipIdxWS(doc, int(node.scanPos), end)
		if pos >= end {
			return -1, false, false
		}
		if node.count == 0 {
			if doc[pos] == '}' {
				node.scanned = true
				node.scanPos = uint32(pos + 1)
				return -1, false, true
			}
		} else {
			if doc[pos] == '}' {
				node.scanned = true
				node.scanPos = uint32(pos + 1)
				return -1, false, true
			}
			if doc[pos] != ',' {
				return -1, false, false
			}
			pos = skipIdxWS(doc, pos+1, end)
			if pos >= end {
				return -1, false, false
			}
		}
		if doc[pos] != '"' {
			return -1, false, false
		}
		key, kEnd, ok := scanIdxKeyString(doc, pos, end)
		if !ok {
			return -1, false, false
		}
		pos = skipIdxWS(doc, kEnd, end)
		if pos >= end || doc[pos] != ':' {
			return -1, false, false
		}
		pos = skipIdxWS(doc, pos+1, end)
		valStart, valEnd, valKind, ok := scanIdxValueSpan(doc, pos, end)
		if !ok {
			return -1, false, false
		}
		node.scanPos = uint32(valEnd)
		// tidwall/gjson returns the first occurrence of duplicate keys.
		if idx.lookupObjectIndexed(node, key) < 0 {
			ei := idx.insertObjectEntry(nodeIdx, key, uint32(valStart), uint32(valEnd), valKind)
			if key == targetKey {
				return ei, true, true
			}
		}
	}
}

func (idx *JSONDocIndex) lookupOrScanArray(nodeIdx int32, targetIdx int) (int, bool, bool) {
	node := &idx.nodes[nodeIdx]
	if targetIdx < len(node.elems) {
		return targetIdx, true, true
	}
	if node.scanned {
		return -1, false, true
	}
	doc := idx.doc
	end := int(node.endPos)
	for {
		node = &idx.nodes[nodeIdx]
		pos := skipIdxWS(doc, int(node.scanPos), end)
		if pos >= end {
			return -1, false, false
		}
		if len(node.elems) == 0 {
			if doc[pos] == ']' {
				node.scanned = true
				node.scanPos = uint32(pos + 1)
				return -1, false, true
			}
		} else {
			if doc[pos] == ']' {
				node.scanned = true
				node.scanPos = uint32(pos + 1)
				return -1, false, true
			}
			if doc[pos] != ',' {
				return -1, false, false
			}
			pos = skipIdxWS(doc, pos+1, end)
			if pos >= end {
				return -1, false, false
			}
		}
		valStart, valEnd, valKind, ok := scanIdxValueSpan(doc, pos, end)
		if !ok {
			return -1, false, false
		}
		node.scanPos = uint32(valEnd)
		node.elems = append(node.elems, jsonIdxSpan{
			valStart: uint32(valStart),
			valEnd:   uint32(valEnd),
			valKind:  valKind,
			child:    -1,
		})
		if len(node.elems)-1 == targetIdx {
			return targetIdx, true, true
		}
	}
}

func splitSimpleGJSONPath(path string, segs []string, escFlags []bool) ([]string, []bool, bool) {
	n := len(path)
	segStart := 0
	i := 0
	for i < n {
		switch path[i] {
		case '|', '*', '?', '#':
			return nil, nil, false
		case '.':
			segs = append(segs, path[segStart:i])
			escFlags = append(escFlags, false)
			i++
			if i < n && (path[i] == '@' || path[i] == '[' || path[i] == '{') {
				return nil, nil, false
			}
			segStart = i
		case '\\':
			var buf [128]byte
			eb := append(buf[:0], path[segStart:i]...)
			i++
			if i < n {
				eb = append(eb, path[i])
				i++
			}
			for i < n {
				c := path[i]
				if c == '\\' {
					i++
					if i < n {
						eb = append(eb, path[i])
						i++
					}
					continue
				}
				if c == '|' || c == '*' || c == '?' || c == '#' {
					return nil, nil, false
				}
				if c == '.' {
					segs = append(segs, string(eb))
					escFlags = append(escFlags, true)
					i++
					if i < n && (path[i] == '@' || path[i] == '[' || path[i] == '{') {
						return nil, nil, false
					}
					segStart = i
					goto nextSeg
				}
				eb = append(eb, c)
				i++
			}
			segs = append(segs, string(eb))
			escFlags = append(escFlags, true)
			return segs, escFlags, true
		default:
			i++
		}
	nextSeg:
	}
	segs = append(segs, path[segStart:n])
	escFlags = append(escFlags, false)
	return segs, escFlags, true
}

func parseDecimalUint(s string) (int, bool) {
	if len(s) == 0 {
		return 0, false
	}
	n := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		if n > (1<<30-1)/10 {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, true
}

func skipIdxWS(s string, i, end int) int {
	for i < end {
		switch s[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

func scanIdxKeyString(s string, i, end int) (string, int, bool) {
	// s[i] == '"'
	i++
	start := i
	for i < end {
		c := s[i]
		if c == '"' {
			return s[start:i], i + 1, true
		}
		if c == '\\' {
			// Finish scanning the escaped string to locate its closing quote.
			strEnd, ok := scanIdxStringEnd(s, i, end)
			if !ok {
				return "", strEnd, false
			}
			return UnescapeGJSONString(s[start : strEnd-1]), strEnd, true
		}
		if c < 0x20 {
			return "", i, false
		}
		i++
	}
	return "", i, false
}

func scanIdxStringEnd(s string, i, end int) (int, bool) {
	for i < end {
		c := s[i]
		if c == '"' {
			return i + 1, true
		}
		if c == '\\' {
			i += 2
			if i > end {
				return end, false
			}
			continue
		}
		if c < 0x20 {
			return i, false
		}
		i++
	}
	return i, false
}

func scanIdxValueSpan(s string, i, end int) (int, int, JSONValueKind, bool) {
	if i >= end {
		return 0, i, JSONKindNull, false
	}
	start := i
	switch s[i] {
	case '"':
		i++
		escaped := false
		for i < end {
			c := s[i]
			if c == '"' {
				if escaped {
					return start, i + 1, JSONKindStringEscaped, true
				}
				return start, i + 1, JSONKindString, true
			}
			if c == '\\' {
				escaped = true
				i += 2
				if i > end {
					return 0, end, JSONKindNull, false
				}
				continue
			}
			if c < 0x20 {
				return 0, i, JSONKindNull, false
			}
			i++
		}
		return 0, i, JSONKindNull, false

	case '{', '[':
		kind := JSONKindObject
		wantClose := byte('}')
		if s[i] == '[' {
			kind = JSONKindArray
			wantClose = ']'
		}
		var stack [64]byte
		stack[0] = wantClose
		depth := 1
		i++
		for i < end {
			c := s[i]
			switch c {
			case '"':
				nextI, ok := scanIdxStringEnd(s, i+1, end)
				if !ok {
					return 0, nextI, JSONKindNull, false
				}
				i = nextI
				continue
			case '{':
				if depth < len(stack) {
					stack[depth] = '}'
				}
				depth++
			case '[':
				if depth < len(stack) {
					stack[depth] = ']'
				}
				depth++
			case '}', ']':
				depth--
				if depth < 0 {
					return 0, i, JSONKindNull, false
				}
				if depth < len(stack) && stack[depth] != c {
					return 0, i, JSONKindNull, false
				}
				if depth == 0 {
					return start, i + 1, kind, true
				}
			}
			i++
		}
		return 0, i, JSONKindNull, false

	case 't':
		if i+4 <= end && s[i:i+4] == "true" && isIdxDelim(s, i+4, end) {
			return start, i + 4, JSONKindTrue, true
		}
		return 0, i, JSONKindNull, false

	case 'f':
		if i+5 <= end && s[i:i+5] == "false" && isIdxDelim(s, i+5, end) {
			return start, i + 5, JSONKindFalse, true
		}
		return 0, i, JSONKindNull, false

	case 'n':
		if i+4 <= end && s[i:i+4] == "null" && isIdxDelim(s, i+4, end) {
			return start, i + 4, JSONKindNull, true
		}
		return 0, i, JSONKindNull, false

	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		if s[i] == '-' {
			i++
			if i >= end {
				return 0, i, JSONKindNull, false
			}
		}
		if s[i] == '0' {
			i++
			if i < end && s[i] >= '0' && s[i] <= '9' {
				return 0, i, JSONKindNull, false
			}
		} else if s[i] >= '1' && s[i] <= '9' {
			for i < end && s[i] >= '0' && s[i] <= '9' {
				i++
			}
		} else {
			return 0, i, JSONKindNull, false
		}
		if i < end && s[i] == '.' {
			i++
			fracStart := i
			for i < end && s[i] >= '0' && s[i] <= '9' {
				i++
			}
			if i == fracStart {
				return 0, i, JSONKindNull, false
			}
		}
		if i < end && (s[i] == 'e' || s[i] == 'E') {
			i++
			if i < end && (s[i] == '+' || s[i] == '-') {
				i++
			}
			expStart := i
			for i < end && s[i] >= '0' && s[i] <= '9' {
				i++
			}
			if i == expStart {
				return 0, i, JSONKindNull, false
			}
		}
		if !isIdxDelim(s, i, end) {
			return 0, i, JSONKindNull, false
		}
		return start, i, JSONKindNumber, true

	default:
		return 0, i, JSONKindNull, false
	}
}

func isIdxDelim(s string, i, end int) bool {
	if i >= end {
		return true
	}
	switch s[i] {
	case ' ', '\t', '\n', '\r', ',', '}', ']':
		return true
	default:
		return false
	}
}

// UnescapeGJSONString unescapes the interior of a JSON string (without outer
// quotes) matching tidwall/gjson's exact escape and UTF-16 surrogate semantics.
func UnescapeGJSONString(s string) string {
	buf := make([]byte, 0, len(s))
	spanStart := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < ' ' {
			buf = append(buf, s[spanStart:i]...)
			return string(buf)
		}
		if c != '\\' {
			continue
		}
		buf = append(buf, s[spanStart:i]...)
		i++
		if i >= len(s) {
			return string(buf)
		}
		switch s[i] {
		case '\\', '/', '"':
			buf = append(buf, s[i])
		case 'b':
			buf = append(buf, '\b')
		case 'f':
			buf = append(buf, '\f')
		case 'n':
			buf = append(buf, '\n')
		case 'r':
			buf = append(buf, '\r')
		case 't':
			buf = append(buf, '\t')
		case 'u':
			if i+5 > len(s) {
				return string(buf)
			}
			r := parseGJSONHex4(s[i+1:])
			i += 5
			if utf16.IsSurrogate(r) {
				if len(s[i:]) >= 6 && s[i] == '\\' && s[i+1] == 'u' {
					r = utf16.DecodeRune(r, parseGJSONHex4(s[i+2:]))
					i += 6
				}
			}
			buf = utf8.AppendRune(buf, r)
			i--
		default:
			return string(buf)
		}
		spanStart = i + 1
	}
	buf = append(buf, s[spanStart:]...)
	return string(buf)
}

func parseGJSONHex4(s string) rune {
	var r rune
	for i := 0; i < 4; i++ {
		c := s[i]
		var d rune
		switch {
		case c >= '0' && c <= '9':
			d = rune(c - '0')
		case c >= 'a' && c <= 'f':
			d = rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = rune(c-'A') + 10
		default:
			return utf8.RuneError
		}
		r = (r << 4) | d
	}
	return r
}
