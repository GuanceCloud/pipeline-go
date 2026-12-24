// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package ptinput

import (
	"sync"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/platypus/pkg/ast"
)

// FieldSlot is a compact compile-time field slot index for O(1) PointView access.
type FieldSlot uint16

// FieldSchema maps static field names referenced by a compiled script to
// contiguous FieldSlot indices (0..Len-1), avoiding repeated O(F) KVs scans.
type FieldSchema struct {
	names         []string
	index         map[string]FieldSlot
	lenMask       uint64    // bit (len & 63) set if any schema key has that length (for len < 64)
	hasLongKey    bool      // true if any schema key has len >= 64
	firstCharMask [4]uint64 // 256-bit mask of first byte of schema keys
	hasEmptyKey   bool
}

// NewFieldSchema builds an immutable FieldSchema from a list of field names.
func NewFieldSchema(names ...string) *FieldSchema {
	fs := &FieldSchema{
		names: make([]string, 0, len(names)),
		index: make(map[string]FieldSlot, len(names)),
	}
	for _, name := range names {
		if name == "_" {
			name = Originkey
		}
		if _, exists := fs.index[name]; exists {
			continue
		}
		fs.index[name] = FieldSlot(len(fs.names))
		fs.names = append(fs.names, name)
		l := len(name)
		if l == 0 {
			fs.hasEmptyKey = true
		} else {
			b := name[0]
			fs.firstCharMask[b>>6] |= uint64(1) << (b & 63)
		}
		if l < 64 {
			fs.lenMask |= uint64(1) << uint(l)
		} else {
			fs.hasLongKey = true
		}
	}
	return fs
}

func (fs *FieldSchema) Len() int {
	if fs == nil {
		return 0
	}
	return len(fs.names)
}

func (fs *FieldSchema) Lookup(name string) (FieldSlot, bool) {
	if fs == nil {
		return 0, false
	}
	slot, ok := fs.index[name]
	return slot, ok
}

func (fs *FieldSchema) Name(slot FieldSlot) string {
	return fs.names[slot]
}

type slotState uint8

const (
	slotMissing slotState = iota
	slotBound             // present in underlying pt.KVs()[kvIdx], unmodified
	slotDirty             // modified or newly added in PointView
	slotDeleted           // deleted in PointView
)

type slotCell struct {
	val    any
	kv     *point.Field // non-nil when bound lazily from pt.KVs()
	dtype  ast.DType
	kvIdx  int32 // index into pt.KVs() or -1 if new
	isTag  bool
	loaded bool
	state  slotState
}

const maxPooledViewSlots = 1024

// PointView provides O(1) compile-time field slot access over a *point.Point
// with single-pass KVs projection binding and dirty-only Commit (supporting
// CommitPrefixError semantics without rolling back prior mutations).
type PointView struct {
	pt       *point.Point
	category point.Category
	schema   *FieldSchema

	cells     []slotCell
	dirtyList []FieldSlot
	dropped   bool
	timeSet   bool
	timeNano  int64
}

var pointViewPool = sync.Pool{
	New: func() any {
		return &PointView{}
	},
}

// AcquirePointView borrows a reusable PointView from the pool.
func AcquirePointView() *PointView {
	pv, _ := pointViewPool.Get().(*PointView)
	return pv
}

// ReleasePointView clears references and returns pv to the pool.
func ReleasePointView(pv *PointView) {
	if pv == nil {
		return
	}
	pv.Reset()
	pointViewPool.Put(pv)
}

// Reset clears per-point state while retaining bounded slot backing capacity.
func (pv *PointView) Reset() {
	if cap(pv.cells) > maxPooledViewSlots {
		pv.cells = nil
		pv.dirtyList = nil
	} else {
		for i := range pv.cells {
			pv.cells[i] = slotCell{kvIdx: -1}
		}
		pv.cells = pv.cells[:0]
		pv.dirtyList = pv.dirtyList[:0]
	}
	pv.pt = nil
	pv.schema = nil
	pv.dropped = false
	pv.timeSet = false
	pv.timeNano = 0
}

// Bind attaches pt to pv under schema using a single linear pass over pt.KVs()
// to project only the fields referenced by schema into O(1) slots.
func (pv *PointView) Bind(pt *point.Point, cat point.Category, schema *FieldSchema) {
	pv.pt = pt
	pv.category = cat
	pv.schema = schema
	pv.dropped = false
	pv.timeSet = false
	pv.timeNano = 0
	pv.dirtyList = pv.dirtyList[:0]

	n := schema.Len()
	if cap(pv.cells) < n {
		pv.cells = make([]slotCell, n)
	} else {
		pv.cells = pv.cells[:n]
	}
	for i := 0; i < n; i++ {
		pv.cells[i] = slotCell{kvIdx: -1, state: slotMissing}
	}
	if pt == nil || n == 0 {
		return
	}

	kvs := pt.KVs()
	lenMask := schema.lenMask
	hasLong := schema.hasLongKey
	fcMask := schema.firstCharMask
	hasEmpty := schema.hasEmptyKey
	smallSchema := n <= 8
	names := schema.names
	idxMap := schema.index
	remaining := n

	for i, kv := range kvs {
		if kv == nil {
			continue
		}
		k := kv.Key
		kl := len(k)
		if kl == 0 {
			if !hasEmpty {
				continue
			}
		} else {
			if kl < 64 {
				if lenMask&(uint64(1)<<uint(kl)) == 0 {
					continue
				}
			} else if !hasLong {
				continue
			}
			b := k[0]
			if fcMask[b>>6]&(uint64(1)<<(b&63)) == 0 {
				continue
			}
		}

		var slot FieldSlot
		found := false
		if smallSchema {
			for s := 0; s < n; s++ {
				if names[s] == k {
					slot = FieldSlot(s)
					found = true
					break
				}
			}
		} else {
			slot, found = idxMap[k]
		}
		if found && pv.cells[slot].state == slotMissing {
			pv.cells[slot] = slotCell{
				kv:    kv,
				kvIdx: int32(i),
				isTag: kv.IsTag,
				state: slotBound,
			}
			remaining--
			if remaining == 0 {
				break
			}
		}
	}
}

// GetSlot reads a projected field slot in O(1) time (decoding kv lazily on first read).
func (pv *PointView) GetSlot(slot FieldSlot) (any, ast.DType, bool) {
	c := &pv.cells[slot]
	if c.state == slotMissing || c.state == slotDeleted {
		return nil, ast.Nil, false
	}
	if !c.loaded && c.kv != nil {
		c.val, c.dtype = getVal(c.kv, false)
		c.loaded = true
	}
	return c.val, c.dtype, true
}

// SetSlot updates or inserts a projected field slot in O(1) time, preserving
// existing tag status unless previously deleted.
func (pv *PointView) SetSlot(slot FieldSlot, val any, dtype ast.DType, asTag bool) {
	c := &pv.cells[slot]
	if c.state != slotDirty && c.state != slotDeleted {
		pv.dirtyList = append(pv.dirtyList, slot)
	}
	if c.state != slotDeleted && c.isTag {
		asTag = true
	}
	c.val = val
	c.kv = nil
	c.dtype = dtype
	c.isTag = asTag
	c.loaded = true
	c.state = slotDirty
}

// DeleteSlot marks a projected field slot deleted in O(1) time.
func (pv *PointView) DeleteSlot(slot FieldSlot) {
	c := &pv.cells[slot]
	if c.state == slotMissing || c.state == slotDeleted {
		return
	}
	if c.state != slotDirty {
		pv.dirtyList = append(pv.dirtyList, slot)
	}
	c.val = nil
	c.kv = nil
	c.dtype = ast.Nil
	c.isTag = false
	c.loaded = false
	c.state = slotDeleted
}

func (pv *PointView) MarkDrop(drop bool) { pv.dropped = drop }
func (pv *PointView) Dropped() bool      { return pv.dropped }
func (pv *PointView) SetTime(ns int64)   { pv.timeNano = ns; pv.timeSet = true }
func (pv *PointView) Point() *point.Point {
	return pv.pt
}

// Commit writes all dirty/deleted slots back to the underlying *point.Point.
// Safe to call after a partial runtime error to honor CommitPrefixError semantics.
func (pv *PointView) Commit() {
	if pv.pt == nil {
		return
	}
	if pv.timeSet {
		pv.pt.PBPoint().Time = pv.timeNano
	}
	if len(pv.dirtyList) == 0 {
		return
	}

	kvs := pv.pt.KVs()
	hasDeletes := false

	for _, slot := range pv.dirtyList {
		c := &pv.cells[slot]
		key := pv.schema.names[slot]
		switch c.state {
		case slotDirty:
			v := c.val
			if c.isTag {
				v, _ = normalVal(v, true, false)
			} else if normalized, ok := normalizePointFieldValue(v); ok {
				v = normalized
			} else {
				v, _ = normalVal(v, false, false)
			}
			kv := point.NewKV(key, v, point.WithKVTagSet(c.isTag))
			if c.kvIdx >= 0 && int(c.kvIdx) < len(kvs) {
				kvs[c.kvIdx] = kv
			} else {
				c.kvIdx = int32(len(kvs))
				kvs = append(kvs, kv)
			}
			c.kv = kv
			c.state = slotBound
		case slotDeleted:
			if c.kvIdx >= 0 && int(c.kvIdx) < len(kvs) {
				kvs[c.kvIdx] = nil
				hasDeletes = true
			}
			c.kvIdx = -1
			c.kv = nil
			c.state = slotMissing
		}
	}

	if hasDeletes {
		// Compact kvs in place and remap surviving cell kvIdx values so
		// subsequent SetSlot/DeleteSlot + Commit cycles target exact slots.
		w := 0
		for oldIdx, kv := range kvs {
			if kv != nil {
				if w != oldIdx {
					kvs[w] = kv
				}
				w++
			}
		}
		for i := w; i < len(kvs); i++ {
			kvs[i] = nil
		}
		kvs = kvs[:w]

		for i := range pv.cells {
			c := &pv.cells[i]
			if c.state == slotBound && c.kv != nil {
				// Find compacted index of c.kv (at or before old c.kvIdx).
				idx := int(c.kvIdx)
				if idx >= len(kvs) {
					idx = len(kvs) - 1
				}
				for idx >= 0 && kvs[idx] != c.kv {
					idx--
				}
				c.kvIdx = int32(idx)
			}
		}
	}

	pv.pt.PBPoint().Fields = kvs
	pv.dirtyList = pv.dirtyList[:0]
}

// BatchResult summarizes a RunBatch execution (suitable for batch-level counter aggregation).
type BatchResult struct {
	Processed int
	Dropped   int
	Errors    int
	Kept      []*point.Point
}

// RunBatch executes fn across a batch of points reusing a single pooled PointView.
// Partial mutations prior to an error are committed (CommitPrefixError invariant).
func RunBatch(
	points []*point.Point,
	cat point.Category,
	schema *FieldSchema,
	fn func(pv *PointView) error,
) BatchResult {
	res := BatchResult{
		Kept: make([]*point.Point, 0, len(points)),
	}
	if len(points) == 0 {
		return res
	}

	pv := AcquirePointView()
	defer ReleasePointView(pv)

	for _, pt := range points {
		res.Processed++
		pv.Bind(pt, cat, schema)
		err := fn(pv)
		if err != nil {
			pv.Commit() // commit prefix mutations even if fn returned an error
			res.Errors++
			res.Kept = append(res.Kept, pt)
			continue
		}
		if pv.Dropped() {
			res.Dropped++
			continue
		}
		pv.Commit()
		res.Kept = append(res.Kept, pt)
	}
	return res
}
