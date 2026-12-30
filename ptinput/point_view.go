// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package ptinput

import (
	"math"
	"sync"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/ptinput/ipdb"
	"github.com/GuanceCloud/pipeline-go/ptinput/plcache"
	"github.com/GuanceCloud/pipeline-go/ptinput/plmap"
	"github.com/GuanceCloud/pipeline-go/ptinput/ptwindow"
	"github.com/GuanceCloud/pipeline-go/ptinput/refertable"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

var (
	_ PlInputPt   = (*PointView)(nil)
	_ FastVMPoint = (*PointView)(nil)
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
	msgSlot       int32 // slot index of "message", or -1 if absent
	timeSlot      int32 // slot index of "time", or -1 if absent
	statusSlot    int32 // slot index of "status", or -1 if absent
}

// NewFieldSchema builds an immutable FieldSchema from a list of field names.
func NewFieldSchema(names ...string) *FieldSchema {
	fs := &FieldSchema{
		names:      make([]string, 0, len(names)),
		index:      make(map[string]FieldSlot, len(names)),
		msgSlot:    -1,
		timeSlot:   -1,
		statusSlot: -1,
	}
	for _, name := range names {
		if name == "_" {
			name = Originkey
		}
		if _, exists := fs.index[name]; exists {
			continue
		}
		if len(fs.names) >= math.MaxUint16 {
			// Guard uint16 FieldSlot overflow; remaining keys fall back to KVs scan.
			break
		}
		slot := FieldSlot(len(fs.names))
		fs.index[name] = slot
		fs.names = append(fs.names, name)
		switch name {
		case Originkey:
			fs.msgSlot = int32(slot)
		case "time":
			fs.timeSlot = int32(slot)
		case "status":
			fs.statusSlot = int32(slot)
		}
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
	if len(fs.names) <= 8 {
		for i, n := range fs.names {
			if n == name {
				return FieldSlot(i), true
			}
		}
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

const (
	cellFlagIsTag uint8 = 1 << iota
	cellFlagLoaded
	cellFlagHasVMVal
)

// slotCell is packed to 64 bytes (1 cache line).
type slotCell struct {
	vmVal  vm.Value     // 32B — zero-boxing scalar value when flags&cellFlagHasVMVal != 0
	val    any          // 16B — boxed value when flags&cellFlagLoaded != 0
	kv     *point.Field // 8B  — non-nil when bound lazily from pt.KVs() or preserved physical field
	kvIdx1 uint32       // 4B  — 1-based index into pt.KVs() (0 means not yet in pt.KVs())
	dtype  uint8        // 1B  — compact ast.DType (values 0..8)
	state  slotState    // 1B
	flags  uint8        // 1B  — cellFlagIsTag | cellFlagLoaded | cellFlagHasVMVal
}

const (
	maxPooledViewSlots    = 1024
	maxPooledDynIdx       = 512
	maxPooledKeyBuf       = 512
	dynIdxMapThreshold    = 8
	baseKVMapThreshold    = 16
	maxDynSlabStringBytes = 256
)

// dynCell buffers mutations to non-schema (dynamic) keys until Commit,
// eliminating O(N^2) linear KVs scans and per-delete compactions.
type dynCell struct {
	key    string
	vmVal  vm.Value
	val    any
	kvIdx1 uint32 // 1-based index into pt.KVs() if originally present (0 if newly added)
	dtype  uint8
	state  slotState // slotDirty or slotDeleted
	flags  uint8     // cellFlagIsTag | cellFlagLoaded | cellFlagHasVMVal
}

// pointViewSlotInput adapts *PointView to vm.SlotInput without altering the
// existing PointView.GetSlot(FieldSlot) signature or allocating per execution.
type pointViewSlotInput struct {
	pv *PointView
}

func (s *pointViewSlotInput) GetSlot(slot uint16) (vm.Value, bool) {
	return s.pv.GetSlotValue(FieldSlot(slot))
}

// PointView provides O(1) compile-time field slot access over a *point.Point
// with single-pass KVs projection binding, zero-boxing vm.SlotInput / FastVMPoint
// access, full PlInputPt compatibility, and dirty-only Commit (supporting
// CommitPrefixError semantics without rolling back prior mutations).
type PointView struct {
	pt       *point.Point
	owner    *Pt // optional backing *Pt when wrapping an existing *Pt in PlScript.Run
	category point.Category
	schema   *FieldSchema

	cells       []slotCell
	dirtyList   []FieldSlot
	dynCells    []dynCell
	dynIdx      map[string]int
	baseKVIdx   map[string]int
	baseKVBuilt bool
	keyBuf      []vm.Value
	remapIdx    []uint32
	dropped     bool
	timeSet     bool
	timeNano    int64

	lastValidJSON   string // memoizes last gjson.Valid-verified string during one point execution
	lastDepthJSON   string // memoizes last jsonMaxDepth-scanned string during one point execution
	lastJSONDepth   int
	lastJSONDepthOK bool
	hasJSONDepth    bool
	jsonIdx         *JSONDocIndex // lazily allocated incremental JSON structural index for gjson/json

	disableStatusMapping bool
	aggBuckets           *plmap.AggBuckets
	ipdb                 ipdb.IPdb
	refTable             refertable.PlReferTables
	cache                *plcache.Cache
	subPlpt              []PlInputPt
	ptWindowPool         *ptwindow.WindowPool
	winKeyVal            [2][]string
	ptWindowRegistered   bool
	ptWinHit             bool
	envMutated           bool

	slotAdapter pointViewSlotInput
}

var pointViewPool = sync.Pool{
	New: func() any {
		pv := &PointView{}
		pv.slotAdapter.pv = pv
		return pv
	},
}

// AcquirePointView borrows a reusable PointView from the pool.
func AcquirePointView() *PointView {
	pv, _ := pointViewPool.Get().(*PointView)
	pv.slotAdapter.pv = pv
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
		clear(pv.cells)
		pv.cells = pv.cells[:0]
		pv.dirtyList = pv.dirtyList[:0]
	}
	pv.resetDynState(true)
	if len(pv.keyBuf) > 0 {
		clear(pv.keyBuf)
		if cap(pv.keyBuf) > maxPooledKeyBuf {
			pv.keyBuf = nil
		} else {
			pv.keyBuf = pv.keyBuf[:0]
		}
	}
	if cap(pv.remapIdx) > maxPooledViewSlots {
		pv.remapIdx = nil
	} else {
		pv.remapIdx = pv.remapIdx[:0]
	}
	pv.pt = nil
	pv.owner = nil
	pv.schema = nil
	pv.dropped = false
	pv.timeSet = false
	pv.timeNano = 0
	pv.lastValidJSON = ""
	pv.lastDepthJSON = ""
	pv.lastJSONDepth = 0
	pv.lastJSONDepthOK = false
	pv.hasJSONDepth = false
	if pv.jsonIdx != nil {
		pv.jsonIdx.Reset()
	}
	pv.disableStatusMapping = false
	pv.aggBuckets = nil
	pv.ipdb = nil
	pv.refTable = nil
	pv.cache = nil
	pv.ptWindowPool = nil
	if pv.ptWindowRegistered {
		pv.winKeyVal = [2][]string{}
		pv.ptWindowRegistered = false
	}
	pv.ptWinHit = false
	pv.envMutated = false
	if len(pv.subPlpt) > 0 {
		clear(pv.subPlpt)
	}
	if cap(pv.subPlpt) > 64 {
		pv.subPlpt = nil
	} else {
		pv.subPlpt = pv.subPlpt[:0]
	}
}

// SlotInput returns a zero-allocation vm.SlotInput backed by pv.
func (pv *PointView) SlotInput() vm.SlotInput {
	pv.slotAdapter.pv = pv
	return &pv.slotAdapter
}

// Schema returns the FieldSchema currently bound to pv.
func (pv *PointView) Schema() *FieldSchema {
	return pv.schema
}

// Bind attaches pt to pv under schema using a single linear pass over pt.KVs()
// to project only the fields referenced by schema into O(1) slots.
func (pv *PointView) Bind(pt *point.Point, cat point.Category, schema *FieldSchema) {
	pv.PrepareBatch(cat, schema, nil, nil, nil, nil, nil)
	pv.RebindBatchPoint(pt)
}

// PrepareBatch configures batch-constant metadata and script/enrichment
// dependencies once before iterating over a batch of points with RebindBatchPoint.
func (pv *PointView) PrepareBatch(
	cat point.Category,
	schema *FieldSchema,
	bkt *plmap.AggBuckets,
	cache *plcache.Cache,
	win *ptwindow.WindowPool,
	db ipdb.IPdb,
	ref refertable.PlReferTables,
) {
	pv.owner = nil
	pv.category = cat
	pv.schema = schema
	pv.aggBuckets = bkt
	pv.cache = cache
	pv.ptWindowPool = win
	pv.ipdb = db
	pv.refTable = ref
	pv.envMutated = false
	pv.slotAdapter.pv = pv

	n := schema.Len()
	if cap(pv.cells) < n {
		pv.cells = make([]slotCell, n)
	} else {
		pv.cells = pv.cells[:n]
	}
	if cap(pv.dirtyList) < n {
		pv.dirtyList = make([]FieldSlot, 0, n)
	} else {
		pv.dirtyList = pv.dirtyList[:0]
	}
}

// RebindBatchPoint resets per-point state and projects pt's KVs into the
// pre-configured batch PointView without rewriting batch-constant pointers.
func (pv *PointView) RebindBatchPoint(pt *point.Point) {
	pv.disableStatusMapping = false
	if pv.ptWindowRegistered {
		pv.winKeyVal = [2][]string{}
		pv.ptWindowRegistered = false
	}
	pv.ptWinHit = false
	if len(pv.subPlpt) > 0 {
		clear(pv.subPlpt)
		if cap(pv.subPlpt) > 64 {
			pv.subPlpt = nil
		} else {
			pv.subPlpt = pv.subPlpt[:0]
		}
	}
	pv.bindPoint(pt, pv.category, pv.schema)
}

// EnvMutated reports whether any batch-constant dependency pointer (AggBuckets,
// Cache, PtWindowPool, IPDB, ReferTables) was modified via a setter since the
// last PrepareBatch call.
func (pv *PointView) EnvMutated() bool {
	return pv.envMutated
}

// BindBatch attaches pt to pv for pooled batch execution with script resources.
func (pv *PointView) BindBatch(
	pt *point.Point,
	cat point.Category,
	schema *FieldSchema,
	bkt *plmap.AggBuckets,
	cache *plcache.Cache,
	win *ptwindow.WindowPool,
) {
	pv.PrepareBatch(cat, schema, bkt, cache, win, nil, nil)
	pv.RebindBatchPoint(pt)
}

// BindPt attaches an existing *Pt wrapper to pv under schema so single-point
// PlScript.Run gets O(1) slot execution while delegating auxiliary state
// (IPDB, ReferTables, AggBuckets, Cache, WindowPool, SubPoints) to owner.
func (pv *PointView) BindPt(owner *Pt, schema *FieldSchema) {
	pv.owner = owner
	pv.disableStatusMapping = owner.disableStatusMapping
	pv.aggBuckets = nil
	pv.ipdb = nil
	pv.refTable = nil
	pv.cache = nil
	pv.ptWindowPool = nil
	pv.envMutated = false
	if pv.ptWindowRegistered {
		pv.winKeyVal = [2][]string{}
		pv.ptWindowRegistered = false
	}
	pv.ptWinHit = false
	pv.bindPoint(owner.pt, owner.category, schema)
	pv.dropped = owner.drop
}

// CommitPt commits dirty slots to the underlying point and synchronizes
// drop/statusMapping flags back to the bound *Pt owner.
func (pv *PointView) CommitPt() {
	pv.Commit()
	if pv.owner != nil {
		pv.owner.drop = pv.dropped
		pv.owner.disableStatusMapping = pv.disableStatusMapping
	}
}

// IsValidJSONCached reports whether s was already validated as valid JSON
// during the current point execution (O(1) pointer+length check for identical strings).
func (pv *PointView) IsValidJSONCached(s string) bool {
	return len(pv.lastValidJSON) > 0 && pv.lastValidJSON == s
}

// CacheValidJSON records s as known-valid JSON for the current point execution.
func (pv *PointView) CacheValidJSON(s string) {
	pv.lastValidJSON = s
}

// CachedJSONDepth returns a memoized jsonMaxDepth result for s within the
// current point execution (O(1) pointer+length check for identical strings).
func (pv *PointView) CachedJSONDepth(s string) (depth int, withinLimit bool, hit bool) {
	if pv.hasJSONDepth && pv.lastDepthJSON == s {
		return pv.lastJSONDepth, pv.lastJSONDepthOK, true
	}
	return 0, false, false
}

// CacheJSONDepth records the jsonMaxDepth scan outcome for s within the
// current point execution.
func (pv *PointView) CacheJSONDepth(s string, depth int, withinLimit bool) {
	pv.lastDepthJSON = s
	pv.lastJSONDepth = depth
	pv.lastJSONDepthOK = withinLimit
	pv.hasJSONDepth = true
}

// JSONIndexLookup resolves a simple gjson path against doc using the PointView's
// pooled incremental JSON structural index.
func (pv *PointView) JSONIndexLookup(doc, path string) (raw string, kind JSONValueKind, found bool, supported bool) {
	if pv.jsonIdx == nil {
		pv.jsonIdx = &JSONDocIndex{}
	}
	return pv.jsonIdx.GetSimple(doc, path)
}

// JSONIndexLookupParts resolves pre-split literal JSON path parts against doc
// using the PointView's pooled incremental JSON structural index.
func (pv *PointView) JSONIndexLookupParts(doc string, parts []string) (raw string, kind JSONValueKind, found bool, supported bool) {
	if pv.jsonIdx == nil {
		pv.jsonIdx = &JSONDocIndex{}
	}
	return pv.jsonIdx.GetParts(doc, parts)
}

// JSONIndexLookupSegments resolves pre-split gjson path segments and optional
// escape flags against doc using the PointView's pooled incremental JSON index.
func (pv *PointView) JSONIndexLookupSegments(doc string, segs []string, escFlags []bool) (raw string, kind JSONValueKind, found bool, supported bool) {
	if pv.jsonIdx == nil {
		pv.jsonIdx = &JSONDocIndex{}
	}
	return pv.jsonIdx.GetSegments(doc, segs, escFlags)
}

// StatusSlot returns the cached FieldSlot for "status" in the bound schema, if present.
func (pv *PointView) StatusSlot() (FieldSlot, bool) {
	if pv.schema != nil && pv.schema.statusSlot >= 0 {
		return FieldSlot(pv.schema.statusSlot), true
	}
	return 0, false
}

func (pv *PointView) bindPoint(pt *point.Point, cat point.Category, schema *FieldSchema) {
	pv.pt = pt
	pv.category = cat
	pv.schema = schema
	pv.dropped = false
	pv.timeSet = false
	pv.timeNano = 0
	pv.lastValidJSON = ""
	pv.lastDepthJSON = ""
	pv.lastJSONDepth = 0
	pv.lastJSONDepthOK = false
	pv.hasJSONDepth = false
	if pv.jsonIdx != nil {
		pv.jsonIdx.Reset()
	}
	pv.dirtyList = pv.dirtyList[:0]
	pv.resetDynState(false)
	pv.slotAdapter.pv = pv

	n := schema.Len()
	if cap(pv.cells) < n {
		pv.cells = make([]slotCell, n)
	} else {
		pv.cells = pv.cells[:n]
		clear(pv.cells)
	}
	if pt == nil || n == 0 {
		return
	}

	kvs := pt.KVs()
	lenMask := schema.lenMask
	hasLong := schema.hasLongKey
	fcMask := schema.firstCharMask
	hasEmpty := schema.hasEmptyKey
	msgSlot := schema.msgSlot
	smallSchema := n <= 8
	names := schema.names
	idxMap := schema.index
	remaining := n

	for i, kv := range kvs {
		if kv == nil {
			continue
		}
		k := kv.Key
		var slot FieldSlot
		var found bool
		if msgSlot >= 0 && k == Originkey {
			slot = FieldSlot(msgSlot)
			found = true
		} else {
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
		}
		if found && pv.cells[slot].state == slotMissing {
			var flags uint8
			if kv.IsTag {
				flags = cellFlagIsTag
			}
			pv.cells[slot] = slotCell{
				kv:     kv,
				kvIdx1: uint32(i + 1),
				state:  slotBound,
				flags:  flags,
			}
			remaining--
			if remaining == 0 {
				break
			}
		}
	}
}

// GetSlotValue reads a projected field slot directly into a zero-boxing vm.Value.
func (pv *PointView) GetSlotValue(slot FieldSlot) (vm.Value, bool) {
	if int(slot) >= len(pv.cells) {
		return vm.Value{}, false
	}
	c := &pv.cells[slot]
	if c.state == slotMissing || c.state == slotDeleted {
		return vm.Value{}, false
	}
	if c.flags&cellFlagHasVMVal != 0 {
		return c.vmVal, true
	}
	if c.kv != nil {
		c.vmVal = kvToVMValue(c.kv)
		c.flags |= cellFlagHasVMVal
		return c.vmVal, true
	}
	if c.flags&cellFlagLoaded != 0 {
		c.vmVal = anyToScalarVMValue(c.val, ast.DType(c.dtype))
		c.flags |= cellFlagHasVMVal
		return c.vmVal, true
	}
	return vm.NilValue(), true
}

func anyToScalarVMValue(val any, dtype ast.DType) vm.Value {
	if val == nil || dtype == ast.Nil {
		return vm.NilValue()
	}
	switch dtype {
	case ast.String:
		if s, ok := val.(string); ok {
			return vm.StringValue(s)
		}
	case ast.Int:
		if n, ok := val.(int64); ok {
			return vm.IntValue(n)
		}
	case ast.Float:
		if f, ok := val.(float64); ok {
			return vm.FloatValue(f)
		}
	case ast.Bool:
		if b, ok := val.(bool); ok {
			return vm.BoolValue(b)
		}
	case ast.List, ast.Map:
		if s, err := Conv2String(val, dtype); err == nil {
			return vm.StringValue(s)
		}
	}
	v, dt := normalVal(val, false, false)
	if dt == ast.Nil {
		return vm.NilValue()
	}
	switch x := v.(type) {
	case string:
		return vm.StringValue(x)
	case int64:
		return vm.IntValue(x)
	case float64:
		return vm.FloatValue(x)
	case bool:
		return vm.BoolValue(x)
	default:
		return vm.NilValue()
	}
}

// SetSlotValue writes a scalar vm.Value into a projected slot in O(1) time
// with zero any-boxing, preserving existing tag status unless previously deleted.
func (pv *PointView) SetSlotValue(slot FieldSlot, val vm.Value, asTag bool) {
	if int(slot) >= len(pv.cells) {
		return
	}
	c := &pv.cells[slot]
	if c.state != slotDirty && c.state != slotDeleted {
		pv.dirtyList = append(pv.dirtyList, slot)
	}
	if c.state != slotDeleted && c.flags&cellFlagIsTag != 0 {
		asTag = true
	}
	if asTag && val.Kind != vm.KindString {
		val = vm.StringValue(vmValueToTagString(val))
	}
	c.vmVal = val
	c.val = nil
	c.kv = nil
	c.dtype = uint8(val.Kind.DType())
	flags := cellFlagHasVMVal
	if asTag {
		flags |= cellFlagIsTag
	}
	c.flags = flags
	c.state = slotDirty
}

// GetSlot reads a projected field slot in O(1) time (decoding kv lazily on first read).
func (pv *PointView) GetSlot(slot FieldSlot) (any, ast.DType, bool) {
	if int(slot) >= len(pv.cells) {
		return nil, ast.Nil, false
	}
	c := &pv.cells[slot]
	if c.state == slotMissing || c.state == slotDeleted {
		return nil, ast.Nil, false
	}
	if c.flags&cellFlagLoaded == 0 {
		if c.kv != nil {
			var dt ast.DType
			c.val, dt = getVal(c.kv, false)
			c.dtype = uint8(dt)
			c.flags |= cellFlagLoaded
		} else if c.flags&cellFlagHasVMVal != 0 {
			var dt ast.DType
			c.val, dt = vmValueToAny(c.vmVal)
			c.dtype = uint8(dt)
			c.flags |= cellFlagLoaded
		}
	}
	dt := ast.DType(c.dtype)
	if dt == ast.Map || dt == ast.List {
		if s, err := Conv2String(c.val, dt); err == nil {
			return s, ast.String, true
		}
	}
	return c.val, dt, true
}

// SetSlot updates or inserts a projected field slot in O(1) time, preserving
// existing tag status unless previously deleted.
func (pv *PointView) SetSlot(slot FieldSlot, val any, dtype ast.DType, asTag bool) {
	if int(slot) >= len(pv.cells) {
		return
	}
	c := &pv.cells[slot]
	if c.state != slotDirty && c.state != slotDeleted {
		pv.dirtyList = append(pv.dirtyList, slot)
	}
	if c.state != slotDeleted && c.flags&cellFlagIsTag != 0 {
		asTag = true
	}
	if asTag {
		if _, ok := val.(string); !ok {
			val, dtype = normalVal(val, true, false)
		} else {
			dtype = ast.String
		}
	}
	c.val = val
	c.vmVal = vm.Value{}
	c.kv = nil
	c.dtype = uint8(dtype)
	flags := cellFlagLoaded
	if asTag {
		flags |= cellFlagIsTag
	}
	c.flags = flags
	c.state = slotDirty
}

// DeleteSlot marks a projected field slot deleted in O(1) time.
func (pv *PointView) DeleteSlot(slot FieldSlot) {
	if int(slot) >= len(pv.cells) {
		return
	}
	c := &pv.cells[slot]
	if c.state == slotMissing || c.state == slotDeleted {
		return
	}
	if c.state != slotDirty {
		pv.dirtyList = append(pv.dirtyList, slot)
	}
	c.val = nil
	c.vmVal = vm.Value{}
	c.kv = nil
	c.dtype = uint8(ast.Nil)
	c.flags = 0
	c.state = slotDeleted
}

func (pv *PointView) invalidateBaseKVIdx() {
	if !pv.baseKVBuilt {
		return
	}
	if len(pv.baseKVIdx) > maxPooledDynIdx {
		pv.baseKVIdx = nil
	} else if len(pv.baseKVIdx) > 0 {
		clear(pv.baseKVIdx)
	}
	pv.baseKVBuilt = false
}

func (pv *PointView) resetDynState(checkCap bool) {
	if len(pv.dynCells) > 0 {
		clear(pv.dynCells)
		if checkCap && cap(pv.dynCells) > maxPooledDynIdx {
			pv.dynCells = nil
		} else {
			pv.dynCells = pv.dynCells[:0]
		}
	} else if checkCap && cap(pv.dynCells) > maxPooledDynIdx {
		pv.dynCells = nil
	}
	if pv.dynIdx != nil {
		if len(pv.dynIdx) > maxPooledDynIdx {
			pv.dynIdx = nil
		} else if len(pv.dynIdx) > 0 {
			clear(pv.dynIdx)
		}
	}
	pv.invalidateBaseKVIdx()
}

func (pv *PointView) lookupDyn(key string) (int, bool) {
	n := len(pv.dynCells)
	if n == 0 {
		return -1, false
	}
	if len(pv.dynIdx) > 0 {
		idx, ok := pv.dynIdx[key]
		return idx, ok
	}
	for i := 0; i < n; i++ {
		if pv.dynCells[i].key == key {
			return i, true
		}
	}
	return -1, false
}

func (pv *PointView) appendDynCell(dc dynCell) int {
	idx := len(pv.dynCells)
	pv.dynCells = append(pv.dynCells, dc)
	if len(pv.dynIdx) > 0 {
		pv.dynIdx[dc.key] = idx
	} else if len(pv.dynCells) > dynIdxMapThreshold {
		if pv.dynIdx == nil {
			pv.dynIdx = make(map[string]int, len(pv.dynCells)*2)
		}
		for i := range pv.dynCells {
			pv.dynIdx[pv.dynCells[i].key] = i
		}
	}
	return idx
}

func (pv *PointView) lookupBaseKV(key string) int {
	if pv.pt == nil {
		return -1
	}
	kvs := pv.pt.KVs()
	if len(kvs) <= baseKVMapThreshold && !pv.baseKVBuilt {
		for i, kv := range kvs {
			if kv != nil && kv.Key == key {
				return i
			}
		}
		return -1
	}
	if !pv.baseKVBuilt {
		if pv.baseKVIdx == nil {
			pv.baseKVIdx = make(map[string]int, len(kvs))
		}
		for i, kv := range kvs {
			if kv != nil {
				if _, exists := pv.baseKVIdx[kv.Key]; !exists {
					pv.baseKVIdx[kv.Key] = i
				}
			}
		}
		pv.baseKVBuilt = true
	}
	if idx, ok := pv.baseKVIdx[key]; ok {
		return idx
	}
	return -1
}

// GetVMValue reads key into a zero-boxing vm.Value using O(1) slot lookup
// when key is in schema, or buffered O(1) dynamic cells / base KVs for dynamic keys.
func (pv *PointView) GetVMValue(key string) (vm.Value, bool) {
	if slot, ok := pv.schema.Lookup(key); ok {
		return pv.GetSlotValue(slot)
	}
	if pv.pt == nil {
		return vm.Value{}, false
	}
	if idx, ok := pv.lookupDyn(key); ok {
		dc := &pv.dynCells[idx]
		if dc.state == slotDeleted {
			return vm.Value{}, false
		}
		if dc.flags&cellFlagHasVMVal != 0 {
			return dc.vmVal, true
		}
		if dc.flags&cellFlagLoaded != 0 {
			dc.vmVal = anyToScalarVMValue(dc.val, ast.DType(dc.dtype))
			dc.flags |= cellFlagHasVMVal
			return dc.vmVal, true
		}
		return vm.NilValue(), true
	}
	if baseIdx := pv.lookupBaseKV(key); baseIdx >= 0 {
		return kvToVMValue(pv.pt.KVs()[baseIdx]), true
	}
	return vm.Value{}, false
}

// SetVMValue writes a scalar vm.Value for key using O(1) slot access when key
// is in schema, or buffered O(1) dynamic cells flushed on Commit.
func (pv *PointView) SetVMValue(key string, val vm.Value, asTag bool) bool {
	if slot, ok := pv.schema.Lookup(key); ok {
		pv.SetSlotValue(slot, val, asTag)
		return true
	}
	if pv.pt == nil {
		return false
	}
	if idx, ok := pv.lookupDyn(key); ok {
		dc := &pv.dynCells[idx]
		if dc.state != slotDeleted && dc.flags&cellFlagIsTag != 0 {
			asTag = true
		}
		if asTag && val.Kind != vm.KindString {
			val = vm.StringValue(vmValueToTagString(val))
		}
		dc.vmVal = val
		dc.val = nil
		dc.dtype = uint8(val.Kind.DType())
		flags := cellFlagHasVMVal
		if asTag {
			flags |= cellFlagIsTag
		}
		dc.flags = flags
		dc.state = slotDirty
		return true
	}
	var kvIdx1 uint32
	if baseIdx := pv.lookupBaseKV(key); baseIdx >= 0 {
		kvIdx1 = uint32(baseIdx + 1)
		if pv.pt.KVs()[baseIdx].IsTag {
			asTag = true
		}
	}
	if asTag && val.Kind != vm.KindString {
		val = vm.StringValue(vmValueToTagString(val))
	}
	flags := cellFlagHasVMVal
	if asTag {
		flags |= cellFlagIsTag
	}
	pv.appendDynCell(dynCell{
		key:    key,
		vmVal:  val,
		kvIdx1: kvIdx1,
		dtype:  uint8(val.Kind.DType()),
		state:  slotDirty,
		flags:  flags,
	})
	return true
}

// DeleteKey deletes key using O(1) slot access when key is in schema, or
// O(1) dynamic tombstone flushed on Commit.
func (pv *PointView) DeleteKey(key string) {
	if slot, ok := pv.schema.Lookup(key); ok {
		pv.DeleteSlot(slot)
		return
	}
	if pv.pt == nil {
		return
	}
	if idx, ok := pv.lookupDyn(key); ok {
		dc := &pv.dynCells[idx]
		dc.val = nil
		dc.vmVal = vm.Value{}
		dc.dtype = uint8(ast.Nil)
		dc.flags = 0
		dc.state = slotDeleted
		return
	}
	if baseIdx := pv.lookupBaseKV(key); baseIdx >= 0 {
		pv.appendDynCell(dynCell{
			key:    key,
			kvIdx1: uint32(baseIdx + 1),
			state:  slotDeleted,
		})
	}
}

func (pv *PointView) compactKVsAndRemap(kvs point.KVs) {
	oldLen := len(kvs)
	if cap(pv.remapIdx) < oldLen {
		pv.remapIdx = make([]uint32, oldLen)
	} else {
		pv.remapIdx = pv.remapIdx[:oldLen]
	}

	w := 0
	for oldIdx, kv := range kvs {
		if kv != nil {
			if w != oldIdx {
				kvs[w] = kv
			}
			w++
			pv.remapIdx[oldIdx] = uint32(w)
		} else {
			pv.remapIdx[oldIdx] = 0
		}
	}
	for i := w; i < oldLen; i++ {
		kvs[i] = nil
	}
	kvs = kvs[:w]

	for i := range pv.cells {
		c := &pv.cells[i]
		if c.kvIdx1 > 0 {
			oldIdx := int(c.kvIdx1) - 1
			if oldIdx < oldLen {
				c.kvIdx1 = pv.remapIdx[oldIdx]
			} else {
				c.kvIdx1 = 0
			}
		}
	}
	pv.pt.PBPoint().Fields = kvs
	pv.invalidateBaseKVIdx()
}

// PlInputPt implementation on *PointView:

func (pv *PointView) GetPtName() string {
	if pv.pt == nil {
		return ""
	}
	return pv.pt.Name()
}

func (pv *PointView) SetPtName(name string) {
	if pv.pt != nil {
		pv.pt.SetName(name)
	}
}

func (pv *PointView) Get(key string) (any, ast.DType, error) {
	if slot, ok := pv.schema.Lookup(key); ok {
		v, dt, found := pv.GetSlot(slot)
		if !found {
			return nil, ast.Nil, ErrKeyNotExist
		}
		return v, dt, nil
	}
	if pv.pt == nil {
		return nil, ast.Nil, ErrKeyNotExist
	}
	if idx, ok := pv.lookupDyn(key); ok {
		dc := &pv.dynCells[idx]
		if dc.state == slotDeleted {
			return nil, ast.Nil, ErrKeyNotExist
		}
		if dc.flags&cellFlagLoaded == 0 && dc.flags&cellFlagHasVMVal != 0 {
			var dt ast.DType
			dc.val, dt = vmValueToAny(dc.vmVal)
			dc.dtype = uint8(dt)
			dc.flags |= cellFlagLoaded
		}
		dt := ast.DType(dc.dtype)
		if dt == ast.Map || dt == ast.List {
			if s, err := Conv2String(dc.val, dt); err == nil {
				return s, ast.String, nil
			}
		}
		return dc.val, dt, nil
	}
	if baseIdx := pv.lookupBaseKV(key); baseIdx >= 0 {
		v, dt := getVal(pv.pt.KVs()[baseIdx], false)
		return v, dt, nil
	}
	return nil, ast.Nil, ErrKeyNotExist
}

func (pv *PointView) GetRaw(key string) (any, ast.DType, error) {
	if slot, ok := pv.schema.Lookup(key); ok {
		c := &pv.cells[slot]
		if c.state == slotMissing || c.state == slotDeleted {
			return nil, ast.Nil, ErrKeyNotExist
		}
		if c.kv != nil {
			v, dt := getVal(c.kv, true)
			return v, dt, nil
		}
		if c.flags&cellFlagLoaded != 0 {
			return c.val, ast.DType(c.dtype), nil
		}
		if c.flags&cellFlagHasVMVal != 0 {
			v, dt := vmValueToAny(c.vmVal)
			return v, dt, nil
		}
		return nil, ast.Nil, nil
	}
	if pv.pt == nil {
		return nil, ast.Nil, ErrKeyNotExist
	}
	if idx, ok := pv.lookupDyn(key); ok {
		dc := &pv.dynCells[idx]
		if dc.state == slotDeleted {
			return nil, ast.Nil, ErrKeyNotExist
		}
		if dc.flags&cellFlagLoaded != 0 {
			return dc.val, ast.DType(dc.dtype), nil
		}
		if dc.flags&cellFlagHasVMVal != 0 {
			v, dt := vmValueToAny(dc.vmVal)
			return v, dt, nil
		}
		return nil, ast.Nil, nil
	}
	if baseIdx := pv.lookupBaseKV(key); baseIdx >= 0 {
		v, dt := getVal(pv.pt.KVs()[baseIdx], true)
		return v, dt, nil
	}
	return nil, ast.Nil, ErrKeyNotExist
}

func (pv *PointView) Set(key string, value any, dtype ast.DType) bool {
	if slot, ok := pv.schema.Lookup(key); ok {
		pv.SetSlot(slot, value, dtype, false)
		return true
	}
	pv.setNonSchema(key, value, dtype, false)
	return true
}

func (pv *PointView) SetTag(key string, value any, dtype ast.DType) bool {
	if slot, ok := pv.schema.Lookup(key); ok {
		pv.SetSlot(slot, value, dtype, true)
		return true
	}
	pv.setNonSchema(key, value, dtype, true)
	return true
}

func (pv *PointView) setNonSchema(key string, v any, dtype ast.DType, asTag bool) {
	if pv.pt == nil {
		return
	}
	if idx, ok := pv.lookupDyn(key); ok {
		dc := &pv.dynCells[idx]
		if dc.state != slotDeleted && dc.flags&cellFlagIsTag != 0 {
			asTag = true
		}
		if asTag {
			if _, ok := v.(string); !ok {
				v, dtype = normalVal(v, true, false)
			} else {
				dtype = ast.String
			}
		}
		dc.val = v
		dc.vmVal = vm.Value{}
		dc.dtype = uint8(dtype)
		flags := cellFlagLoaded
		if asTag {
			flags |= cellFlagIsTag
		}
		dc.flags = flags
		dc.state = slotDirty
		return
	}
	var kvIdx1 uint32
	if baseIdx := pv.lookupBaseKV(key); baseIdx >= 0 {
		kvIdx1 = uint32(baseIdx + 1)
		if pv.pt.KVs()[baseIdx].IsTag {
			asTag = true
		}
	}
	if asTag {
		if _, ok := v.(string); !ok {
			v, dtype = normalVal(v, true, false)
		} else {
			dtype = ast.String
		}
	}
	flags := cellFlagLoaded
	if asTag {
		flags |= cellFlagIsTag
	}
	pv.appendDynCell(dynCell{
		key:    key,
		val:    v,
		kvIdx1: kvIdx1,
		dtype:  uint8(dtype),
		state:  slotDirty,
		flags:  flags,
	})
}

func (pv *PointView) Delete(key string) {
	pv.DeleteKey(key)
}

// RenameSlot renames a schema-projected slot to another schema-projected slot
// in O(1) time, preserving exact physical Field_A/Field_D/Field_U metadata.
func (pv *PointView) RenameSlot(fromSlot, toSlot FieldSlot) {
	if fromSlot == toSlot || int(fromSlot) >= len(pv.cells) || int(toSlot) >= len(pv.cells) {
		return
	}
	fc := &pv.cells[fromSlot]
	if fc.state == slotMissing || fc.state == slotDeleted {
		return
	}
	// Copy value and tag status from `from` onto `to` (overwriting `to`'s previous tag flag).
	tagFlag := fc.flags & cellFlagIsTag
	tc := &pv.cells[toSlot]
	if tc.state != slotDirty && tc.state != slotDeleted {
		pv.dirtyList = append(pv.dirtyList, toSlot)
	}
	if fc.kv != nil {
		// Preserve exact physical *point.Field (Field_A, Field_D, Field_U,
		// metadata) while detaching mutable scalar Val wrappers so a later
		// in-place update on fromSlot cannot corrupt toSlot.
		tc.kv = clonePointFieldRenamed(fc.kv, pv.schema.names[toSlot], tagFlag != 0)
		tc.val = nil
		tc.vmVal = vm.Value{}
		tc.dtype = uint8(ast.Nil)
		tc.flags = tagFlag
		tc.state = slotDirty
	} else if fc.flags&cellFlagLoaded != 0 {
		tc.val = fc.val
		tc.vmVal = vm.Value{}
		tc.kv = nil
		tc.dtype = fc.dtype
		tc.flags = tagFlag | cellFlagLoaded
		tc.state = slotDirty
	} else if fc.flags&cellFlagHasVMVal != 0 {
		tc.vmVal = fc.vmVal
		tc.val = nil
		tc.kv = nil
		tc.dtype = uint8(fc.vmVal.Kind.DType())
		tc.flags = tagFlag | cellFlagHasVMVal
		tc.state = slotDirty
	}
	pv.DeleteSlot(fromSlot)
}

func (pv *PointView) RenameKey(from, to string) error {
	if from == to {
		return nil
	}
	fromSlot, fromInSchema := pv.schema.Lookup(from)
	toSlot, toInSchema := pv.schema.Lookup(to)

	if fromInSchema && toInSchema {
		pv.RenameSlot(fromSlot, toSlot)
		return nil
	}

	// Mixed or non-schema rename: flush pending mutations, rename in KVs, and resync slots.
	pv.Commit()
	if pv.pt == nil {
		return nil
	}
	kvs := pv.pt.KVs()
	idxFrom, idxTo := -1, -1
	for i, kv := range kvs {
		if kv == nil {
			continue
		}
		switch kv.Key {
		case from:
			idxFrom = i
		case to:
			idxTo = i
		}
	}
	if idxFrom < 0 {
		return nil
	}
	movedKV := kvs[idxFrom]
	movedKV.Key = to
	pv.invalidateBaseKVIdx()
	if fromInSchema {
		pv.cells[fromSlot] = slotCell{}
	}
	if toInSchema {
		var flags uint8
		if movedKV.IsTag {
			flags = cellFlagIsTag
		}
		pv.cells[toSlot] = slotCell{
			kv:     movedKV,
			kvIdx1: uint32(idxFrom + 1),
			state:  slotBound,
			flags:  flags,
		}
	}
	if idxTo >= 0 {
		kvs[idxTo] = nil
		pv.compactKVsAndRemap(kvs)
	}
	return nil
}

func (pv *PointView) PtTime() time.Time {
	if pv.timeSet {
		return time.Unix(pv.timeNano/int64(time.Second), pv.timeNano%int64(time.Second))
	}
	if pv.pt == nil {
		return time.Time{}
	}
	return pv.pt.Time()
}

func (pv *PointView) KeyTime2Time() {
	if pv.schema != nil && pv.schema.timeSlot >= 0 {
		slot := FieldSlot(pv.schema.timeSlot)
		c := &pv.cells[slot]
		if c.state == slotMissing || c.state == slotDeleted {
			return
		}
		if v, ok := pv.GetSlotValue(slot); ok && v.Kind == vm.KindInt && v.Int() != 0 {
			pv.SetTime(v.Int())
		}
		pv.DeleteSlot(slot)
		return
	}
	if pv.pt == nil {
		return
	}
	if v, ok := pv.GetVMValue("time"); ok {
		if v.Kind == vm.KindInt && v.Int() != 0 {
			pv.SetTime(v.Int())
		}
		pv.DeleteKey("time")
	}
}

func (pv *PointView) MarkDrop(drop bool) { pv.dropped = drop }
func (pv *PointView) Dropped() bool      { return pv.dropped }
func (pv *PointView) SetTime(ns int64)   { pv.timeNano = ns; pv.timeSet = true }
func (pv *PointView) Category() point.Category {
	return pv.category
}

// CollectKeys gathers all live tag/field keys into pv's pooled scratch slice
// without forcing an intermediate Commit(). Callers must consume/copy the
// returned slice before the next CollectKeys or Reset call.
func (pv *PointView) CollectKeys(tags, fields bool) []vm.Value {
	buf := pv.keyBuf[:0]
	if pv.pt == nil || (!tags && !fields) {
		pv.keyBuf = buf
		return buf
	}
	kvs := pv.pt.KVs()
	for i, kv := range kvs {
		if kv == nil {
			continue
		}
		idx1 := uint32(i + 1)
		if slot, ok := pv.schema.Lookup(kv.Key); ok {
			c := &pv.cells[slot]
			if c.kvIdx1 == idx1 || (c.kvIdx1 == 0 && (c.state == slotDeleted || c.state == slotDirty)) {
				if c.state == slotDeleted || c.state == slotMissing {
					continue
				}
				if c.state == slotDirty {
					isTag := c.flags&cellFlagIsTag != 0
					if isTag {
						if tags && (c.kv == nil || isPointFieldString(c.kv)) {
							buf = append(buf, vm.StringValue(kv.Key))
						}
					} else if fields {
						buf = append(buf, vm.StringValue(kv.Key))
					}
					continue
				}
			}
		} else if dIdx, ok := pv.lookupDyn(kv.Key); ok {
			dc := &pv.dynCells[dIdx]
			if dc.kvIdx1 == idx1 {
				if dc.state == slotDeleted {
					continue
				}
				isTag := dc.flags&cellFlagIsTag != 0
				if (isTag && tags) || (!isTag && fields) {
					buf = append(buf, vm.StringValue(kv.Key))
				}
				continue
			}
		}
		if kv.IsTag {
			if tags && isPointFieldString(kv) {
				buf = append(buf, vm.StringValue(kv.Key))
			}
		} else if fields {
			buf = append(buf, vm.StringValue(kv.Key))
		}
	}
	for _, slot := range pv.dirtyList {
		c := &pv.cells[slot]
		if c.state != slotDirty || c.kvIdx1 != 0 {
			continue
		}
		isTag := c.flags&cellFlagIsTag != 0
		if isTag {
			if tags && (c.kv == nil || isPointFieldString(c.kv)) {
				buf = append(buf, vm.StringValue(pv.schema.names[slot]))
			}
		} else if fields {
			buf = append(buf, vm.StringValue(pv.schema.names[slot]))
		}
	}
	for i := range pv.dynCells {
		dc := &pv.dynCells[i]
		if dc.state != slotDirty || dc.kvIdx1 != 0 {
			continue
		}
		isTag := dc.flags&cellFlagIsTag != 0
		if (isTag && tags) || (!isTag && fields) {
			buf = append(buf, vm.StringValue(dc.key))
		}
	}
	pv.keyBuf = buf
	return buf
}

// ClearKeyBuf clears references in pv's CollectKeys scratch slice.
func (pv *PointView) ClearKeyBuf() {
	if len(pv.keyBuf) > 0 {
		clear(pv.keyBuf)
		if cap(pv.keyBuf) > maxPooledKeyBuf {
			pv.keyBuf = nil
		} else {
			pv.keyBuf = pv.keyBuf[:0]
		}
	}
}

func isPointFieldString(kv *point.Field) bool {
	_, ok := kv.Val.(*point.Field_S)
	return ok
}

func (pv *PointView) Point() *point.Point {
	if len(pv.dirtyList) > 0 || len(pv.dynCells) > 0 || pv.timeSet {
		pv.Commit()
	}
	return pv.pt
}

func (pv *PointView) Tags() map[string]string {
	pt := pv.Point()
	if pt == nil {
		return nil
	}
	kvs := pt.KVs()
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

func (pv *PointView) Fields() map[string]any {
	pt := pv.Point()
	if pt == nil {
		return nil
	}
	kvs := pt.KVs()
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

func (pv *PointView) GetStatusMapping() bool {
	return !pv.disableStatusMapping
}

func (pv *PointView) SetStatusMapping(val bool) {
	pv.disableStatusMapping = !val
}

func (pv *PointView) GetAggBuckets() *plmap.AggBuckets {
	if pv.owner != nil {
		return pv.owner.GetAggBuckets()
	}
	return pv.aggBuckets
}

func (pv *PointView) SetAggBuckets(buks *plmap.AggBuckets) {
	if pv.owner != nil {
		pv.owner.SetAggBuckets(buks)
		return
	}
	pv.aggBuckets = buks
	pv.envMutated = true
}

func (pv *PointView) SetPtWinPool(w *ptwindow.WindowPool) {
	if pv.owner != nil {
		pv.owner.SetPtWinPool(w)
		return
	}
	pv.ptWindowPool = w
	pv.envMutated = true
}

func (pv *PointView) GetPtWinPool() *ptwindow.WindowPool {
	if pv.owner != nil {
		return pv.owner.GetPtWinPool()
	}
	return pv.ptWindowPool
}

func (pv *PointView) PtWinRegister(before, after int, k, v []string) {
	if pv.owner != nil {
		pv.owner.PtWinRegister(before, after, k, v)
		return
	}
	if len(k) != len(v) || len(k) == 0 {
		return
	}
	if pv.ptWindowPool != nil && !pv.ptWindowRegistered {
		pv.ptWindowRegistered = true
		pv.ptWindowPool.Register(before, after, k, v)
		pv.winKeyVal = [2][]string{k, v}
	}
}

func (pv *PointView) PtWinHit() {
	if pv.owner != nil {
		pv.owner.PtWinHit()
		return
	}
	if pv.ptWindowPool != nil && pv.ptWindowRegistered {
		if len(pv.winKeyVal[0]) != len(pv.winKeyVal[1]) || len(pv.winKeyVal[0]) == 0 {
			return
		}
		pv.ptWinHit = true
	}
}

func (pv *PointView) CallbackPtWinMove() (result []*point.Point) {
	if pv.owner != nil {
		pv.CommitPt()
		return pv.owner.CallbackPtWinMove()
	}
	if pv.ptWindowPool != nil && pv.ptWindowRegistered {
		hit := pv.ptWinHit
		pv.ptWinHit = false
		if v, ok := pv.ptWindowPool.Get(pv.winKeyVal[0], pv.winKeyVal[1]); ok {
			if pv.Dropped() {
				result = v.MoveWithHit(pv.Point(), hit)
			} else {
				result = v.MoveWithHit(nil, hit)
			}
		}
	}
	return
}

func (pv *PointView) AppendSubPoint(plpt PlInputPt) {
	if pv.owner != nil {
		pv.owner.AppendSubPoint(plpt)
		return
	}
	pv.subPlpt = append(pv.subPlpt, plpt)
}

func (pv *PointView) GetSubPoint() []PlInputPt {
	if pv.owner != nil {
		return pv.owner.GetSubPoint()
	}
	return pv.subPlpt
}

func (pv *PointView) ClearSubPoints() {
	if pv.owner != nil {
		pv.owner.ClearSubPoints()
		return
	}
	clear(pv.subPlpt)
	pv.subPlpt = pv.subPlpt[:0]
}

func (pv *PointView) GetIPDB() ipdb.IPdb {
	if pv.owner != nil {
		return pv.owner.GetIPDB()
	}
	return pv.ipdb
}

func (pv *PointView) SetIPDB(db ipdb.IPdb) {
	if pv.owner != nil {
		pv.owner.SetIPDB(db)
		return
	}
	pv.ipdb = db
	pv.envMutated = true
}

func (pv *PointView) GetPlReferTables() refertable.PlReferTables {
	if pv.owner != nil {
		return pv.owner.GetPlReferTables()
	}
	return pv.refTable
}

func (pv *PointView) SetPlReferTables(refTable refertable.PlReferTables) {
	if pv.owner != nil {
		pv.owner.SetPlReferTables(refTable)
		return
	}
	pv.refTable = refTable
	pv.envMutated = true
}

func (pv *PointView) GetCache() *plcache.Cache {
	if pv.owner != nil {
		return pv.owner.GetCache()
	}
	return pv.cache
}

func (pv *PointView) SetCache(c *plcache.Cache) {
	if pv.owner != nil {
		pv.owner.SetCache(c)
		return
	}
	pv.cache = c
	pv.envMutated = true
}

// Commit writes all dirty/deleted slots back to the underlying *point.Point.
// Safe to call after a partial runtime error to honor CommitPrefixError semantics.
func (pv *PointView) Commit() {
	if pv.pt == nil {
		return
	}
	if pv.timeSet {
		pv.pt.PBPoint().Time = pv.timeNano
		pv.timeSet = false
	}
	if len(pv.dirtyList) == 0 && len(pv.dynCells) == 0 {
		return
	}

	kvs := pv.pt.KVs()
	origKVLen := len(kvs)
	useSlab := point.GetPointPool() == nil

	var newAppends, nS, nI, nF, nB int
	for _, slot := range pv.dirtyList {
		c := &pv.cells[slot]
		if c.state != slotDirty {
			continue
		}
		isAppend := c.kvIdx1 == 0 || int(c.kvIdx1-1) >= origKVLen
		if isAppend {
			newAppends++
		}
		if !useSlab || c.kv != nil {
			continue
		}
		if c.flags&(cellFlagHasVMVal|cellFlagLoaded) == cellFlagHasVMVal {
			asTag := c.flags&cellFlagIsTag != 0
			if !isAppend && canUpdatePointFieldVM(kvs[c.kvIdx1-1], c.vmVal, asTag) {
				continue
			}
			if asTag {
				nS++
			} else {
				switch c.vmVal.Kind {
				case vm.KindString:
					nS++
				case vm.KindInt:
					nI++
				case vm.KindFloat:
					nF++
				case vm.KindBool:
					nB++
				}
			}
		}
	}
	for i := range pv.dynCells {
		dc := &pv.dynCells[i]
		if dc.state != slotDirty {
			continue
		}
		isAppend := dc.kvIdx1 == 0 || int(dc.kvIdx1-1) >= origKVLen
		if isAppend {
			newAppends++
		}
		if !useSlab {
			continue
		}
		if dc.flags&(cellFlagHasVMVal|cellFlagLoaded) == cellFlagHasVMVal {
			asTag := dc.flags&cellFlagIsTag != 0
			if !isAppend && canUpdatePointFieldVM(kvs[dc.kvIdx1-1], dc.vmVal, asTag) {
				continue
			}
			if asTag {
				if dc.vmVal.Kind != vm.KindString || len(dc.vmVal.Str) <= maxDynSlabStringBytes {
					nS++
				}
			} else {
				switch dc.vmVal.Kind {
				case vm.KindString:
					if len(dc.vmVal.Str) <= maxDynSlabStringBytes {
						nS++
					}
				case vm.KindInt:
					nI++
				case vm.KindFloat:
					nF++
				case vm.KindBool:
					nB++
				}
			}
		}
	}

	if newAppends > 0 && len(kvs)+newAppends > cap(kvs) {
		grown := make(point.KVs, len(kvs), len(kvs)+newAppends)
		copy(grown, kvs)
		kvs = grown
	}

	var (
		slabS                  []fieldWithS
		slabI                  []fieldWithI
		slabF                  []fieldWithF
		slabB                  []fieldWithB
		idxS, idxI, idxF, idxB int
	)
	if useSlab {
		if nS > 0 {
			slabS = make([]fieldWithS, nS)
		}
		if nI > 0 {
			slabI = make([]fieldWithI, nI)
		}
		if nF > 0 {
			slabF = make([]fieldWithF, nF)
		}
		if nB > 0 {
			slabB = make([]fieldWithB, nB)
		}
	}

	hasDeletes := false

	for _, slot := range pv.dirtyList {
		c := &pv.cells[slot]
		key := pv.schema.names[slot]
		switch c.state {
		case slotDirty:
			asTag := c.flags&cellFlagIsTag != 0
			if c.kv != nil {
				// Preserved physical *point.Field (e.g. from RenameKey): commit
				// verbatim even if GetSlotValue cached a scalar vmVal representation.
				kv := c.kv
				kv.Key = key
				kv.IsTag = asTag
				if c.kvIdx1 > 0 && int(c.kvIdx1-1) < len(kvs) {
					kvs[c.kvIdx1-1] = kv
				} else {
					c.kvIdx1 = uint32(len(kvs) + 1)
					kvs = append(kvs, kv)
				}
				c.state = slotBound
				continue
			}

			if c.flags&(cellFlagHasVMVal|cellFlagLoaded) == cellFlagHasVMVal {
				existingIdx := -1
				if c.kvIdx1 > 0 && int(c.kvIdx1-1) < len(kvs) {
					existingIdx = int(c.kvIdx1 - 1)
					if updatePointFieldVM(kvs[existingIdx], c.vmVal, asTag) {
						c.kv = kvs[existingIdx]
						c.state = slotBound
						continue
					}
				}
				var kv *point.Field
				if useSlab {
					v := c.vmVal
					if asTag {
						s := v.Str
						if v.Kind != vm.KindString {
							s = vmValueToTagString(v)
						}
						w := &slabS[idxS]
						idxS++
						w.f.Key = key
						w.f.IsTag = true
						w.v.S = s
						w.f.Val = &w.v
						kv = &w.f
					} else {
						switch v.Kind {
						case vm.KindString:
							w := &slabS[idxS]
							idxS++
							w.f.Key = key
							w.v.S = v.Str
							w.f.Val = &w.v
							kv = &w.f
						case vm.KindInt:
							w := &slabI[idxI]
							idxI++
							w.f.Key = key
							w.v.I = v.Int()
							w.f.Val = &w.v
							kv = &w.f
						case vm.KindFloat:
							w := &slabF[idxF]
							idxF++
							w.f.Key = key
							w.v.F = v.Float()
							w.f.Val = &w.v
							kv = &w.f
						case vm.KindBool:
							w := &slabB[idxB]
							idxB++
							w.f.Key = key
							w.v.B = v.Bool()
							w.f.Val = &w.v
							kv = &w.f
						default:
							kv = point.NewKV(key, nil)
						}
					}
				} else {
					kv = newPointFieldVM(key, c.vmVal, asTag)
				}
				if existingIdx >= 0 {
					kvs[existingIdx] = kv
				} else {
					c.kvIdx1 = uint32(len(kvs) + 1)
					kvs = append(kvs, kv)
				}
				c.kv = kv
				c.state = slotBound
				continue
			}

			v := c.val
			if asTag {
				if _, ok := v.(string); !ok {
					v, _ = normalVal(v, true, false)
				}
			} else {
				switch v.(type) {
				case string, int64, float64, bool:
				default:
					if normalized, ok := normalizePointFieldValue(v); ok {
						v = normalized
					} else {
						v, _ = normalVal(v, false, false)
					}
				}
			}
			kv := newPointField(key, v, asTag)
			if c.kvIdx1 > 0 && int(c.kvIdx1-1) < len(kvs) {
				kvs[c.kvIdx1-1] = kv
			} else {
				c.kvIdx1 = uint32(len(kvs) + 1)
				kvs = append(kvs, kv)
			}
			c.kv = kv
			c.state = slotBound
		case slotDeleted:
			if c.kvIdx1 > 0 && int(c.kvIdx1-1) < len(kvs) {
				kvs[c.kvIdx1-1] = nil
				hasDeletes = true
			}
			c.kvIdx1 = 0
			c.kv = nil
			c.flags = 0
			c.state = slotMissing
		}
	}

	for i := range pv.dynCells {
		dc := &pv.dynCells[i]
		key := dc.key
		switch dc.state {
		case slotDirty:
			asTag := dc.flags&cellFlagIsTag != 0
			if dc.flags&(cellFlagHasVMVal|cellFlagLoaded) == cellFlagHasVMVal {
				existingIdx := -1
				if dc.kvIdx1 > 0 && int(dc.kvIdx1-1) < len(kvs) {
					existingIdx = int(dc.kvIdx1 - 1)
					if updatePointFieldVM(kvs[existingIdx], dc.vmVal, asTag) {
						continue
					}
				}
				var kv *point.Field
				v := dc.vmVal
				if useSlab && (!asTag && (v.Kind != vm.KindString || len(v.Str) <= maxDynSlabStringBytes) ||
					asTag && (v.Kind != vm.KindString || len(v.Str) <= maxDynSlabStringBytes)) {
					if asTag {
						s := v.Str
						if v.Kind != vm.KindString {
							s = vmValueToTagString(v)
						}
						w := &slabS[idxS]
						idxS++
						w.f.Key = key
						w.f.IsTag = true
						w.v.S = s
						w.f.Val = &w.v
						kv = &w.f
					} else {
						switch v.Kind {
						case vm.KindString:
							w := &slabS[idxS]
							idxS++
							w.f.Key = key
							w.v.S = v.Str
							w.f.Val = &w.v
							kv = &w.f
						case vm.KindInt:
							w := &slabI[idxI]
							idxI++
							w.f.Key = key
							w.v.I = v.Int()
							w.f.Val = &w.v
							kv = &w.f
						case vm.KindFloat:
							w := &slabF[idxF]
							idxF++
							w.f.Key = key
							w.v.F = v.Float()
							w.f.Val = &w.v
							kv = &w.f
						case vm.KindBool:
							w := &slabB[idxB]
							idxB++
							w.f.Key = key
							w.v.B = v.Bool()
							w.f.Val = &w.v
							kv = &w.f
						default:
							kv = point.NewKV(key, nil)
						}
					}
				} else {
					kv = newPointFieldVM(key, v, asTag)
				}
				if existingIdx >= 0 {
					kvs[existingIdx] = kv
				} else {
					kvs = append(kvs, kv)
				}
				continue
			}

			v := dc.val
			if asTag {
				if _, ok := v.(string); !ok {
					v, _ = normalVal(v, true, false)
				}
			} else {
				switch v.(type) {
				case string, int64, float64, bool:
				default:
					if normalized, ok := normalizePointFieldValue(v); ok {
						v = normalized
					} else {
						v, _ = normalVal(v, false, false)
					}
				}
			}
			kv := newPointField(key, v, asTag)
			if dc.kvIdx1 > 0 && int(dc.kvIdx1-1) < len(kvs) {
				kvs[dc.kvIdx1-1] = kv
			} else {
				kvs = append(kvs, kv)
			}
		case slotDeleted:
			if dc.kvIdx1 > 0 && int(dc.kvIdx1-1) < len(kvs) {
				kvs[dc.kvIdx1-1] = nil
				hasDeletes = true
			}
		}
	}

	if hasDeletes {
		pv.compactKVsAndRemap(kvs)
	} else {
		pv.pt.PBPoint().Fields = kvs
	}
	pv.dirtyList = pv.dirtyList[:0]
	pv.resetDynState(false)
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
	pv.PrepareBatch(cat, schema, nil, nil, nil, nil, nil)

	for _, pt := range points {
		res.Processed++
		if pv.EnvMutated() {
			pv.PrepareBatch(cat, schema, nil, nil, nil, nil, nil)
		}
		pv.RebindBatchPoint(pt)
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
