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
	timeSlot      int32 // slot index of "time", or -1 if absent
	statusSlot    int32 // slot index of "status", or -1 if absent
}

// NewFieldSchema builds an immutable FieldSchema from a list of field names.
func NewFieldSchema(names ...string) *FieldSchema {
	fs := &FieldSchema{
		names:      make([]string, 0, len(names)),
		index:      make(map[string]FieldSlot, len(names)),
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

type slotCell struct {
	vmVal    vm.Value     // zero-boxing scalar value when hasVMVal == true
	val      any          // boxed value when loaded == true (legacy GetSlot or composite value)
	kv       *point.Field // non-nil when bound lazily from pt.KVs()
	dtype    ast.DType
	kvIdx1   uint32 // 1-based index into pt.KVs() (0 means not yet in pt.KVs()); zero value is slotMissing!
	isTag    bool
	loaded   bool
	hasVMVal bool
	state    slotState
}

const maxPooledViewSlots = 1024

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

	cells     []slotCell
	dirtyList []FieldSlot
	dropped   bool
	timeSet   bool
	timeNano  int64

	lastValidJSON string // memoizes last gjson.Valid-verified string during one point execution

	disableStatusMapping bool
	aggBuckets           *plmap.AggBuckets
	ipdb                 ipdb.IPdb
	refTable             refertable.PlReferTables
	cache                *plcache.Cache
	subPlpt              []PlInputPt
	ptWindowPool         *ptwindow.WindowPool
	winKeyVal            [2][]string
	ptWindowRegistered   bool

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
	pv.pt = nil
	pv.owner = nil
	pv.schema = nil
	pv.dropped = false
	pv.timeSet = false
	pv.timeNano = 0
	pv.lastValidJSON = ""
	pv.disableStatusMapping = false
	pv.aggBuckets = nil
	pv.ipdb = nil
	pv.refTable = nil
	pv.cache = nil
	pv.ptWindowPool = nil
	pv.winKeyVal = [2][]string{}
	pv.ptWindowRegistered = false
	for i := range pv.subPlpt {
		pv.subPlpt[i] = nil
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
	pv.owner = nil
	pv.disableStatusMapping = false
	pv.aggBuckets = nil
	pv.ipdb = nil
	pv.refTable = nil
	pv.cache = nil
	pv.ptWindowPool = nil
	pv.winKeyVal = [2][]string{}
	pv.ptWindowRegistered = false
	for i := range pv.subPlpt {
		pv.subPlpt[i] = nil
	}
	pv.subPlpt = pv.subPlpt[:0]
	pv.bindPoint(pt, cat, schema)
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
	pv.owner = nil
	pv.disableStatusMapping = false
	pv.aggBuckets = bkt
	pv.ipdb = nil
	pv.refTable = nil
	pv.cache = cache
	pv.ptWindowPool = win
	pv.winKeyVal = [2][]string{}
	pv.ptWindowRegistered = false
	for i := range pv.subPlpt {
		pv.subPlpt[i] = nil
	}
	pv.subPlpt = pv.subPlpt[:0]
	pv.bindPoint(pt, cat, schema)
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
	pv.winKeyVal = [2][]string{}
	pv.ptWindowRegistered = false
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
	pv.dirtyList = pv.dirtyList[:0]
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
				kv:     kv,
				kvIdx1: uint32(i + 1),
				isTag:  kv.IsTag,
				state:  slotBound,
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
	if c.hasVMVal {
		return c.vmVal, true
	}
	if c.kv != nil {
		c.vmVal = kvToVMValue(c.kv)
		c.hasVMVal = true
		return c.vmVal, true
	}
	if c.loaded {
		c.vmVal = anyToScalarVMValue(c.val, c.dtype)
		c.hasVMVal = true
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
	c := &pv.cells[slot]
	if c.state != slotDirty && c.state != slotDeleted {
		pv.dirtyList = append(pv.dirtyList, slot)
	}
	if c.state != slotDeleted && c.isTag {
		asTag = true
	}
	if asTag && val.Kind != vm.KindString {
		val = vm.StringValue(vmValueToTagString(val))
	}
	c.vmVal = val
	c.val = nil
	c.kv = nil
	c.dtype = val.Kind.DType()
	c.isTag = asTag
	c.loaded = false
	c.hasVMVal = true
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
	if !c.loaded {
		if c.hasVMVal {
			c.val, c.dtype = vmValueToAny(c.vmVal)
			c.loaded = true
		} else if c.kv != nil {
			c.val, c.dtype = getVal(c.kv, false)
			c.loaded = true
		}
	}
	if c.dtype == ast.Map || c.dtype == ast.List {
		if s, err := Conv2String(c.val, c.dtype); err == nil {
			return s, ast.String, true
		}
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
	c.dtype = dtype
	c.isTag = asTag
	c.loaded = true
	c.hasVMVal = false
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
	c.dtype = ast.Nil
	c.isTag = false
	c.loaded = false
	c.hasVMVal = false
	c.state = slotDeleted
}

// GetVMValue reads key into a zero-boxing vm.Value using O(1) slot lookup
// when key is in schema, falling back to underlying pt.KVs() for dynamic keys.
func (pv *PointView) GetVMValue(key string) (vm.Value, bool) {
	if slot, ok := pv.schema.Lookup(key); ok {
		return pv.GetSlotValue(slot)
	}
	if pv.pt == nil {
		return vm.Value{}, false
	}
	kv := pv.pt.KVs().Get(key)
	if kv == nil {
		return vm.Value{}, false
	}
	return kvToVMValue(kv), true
}

// SetVMValue writes a scalar vm.Value for key using O(1) slot access when key
// is in schema, or updating underlying pt.KVs() directly for dynamic keys.
func (pv *PointView) SetVMValue(key string, val vm.Value, asTag bool) bool {
	if slot, ok := pv.schema.Lookup(key); ok {
		pv.SetSlotValue(slot, val, asTag)
		return true
	}
	if pv.pt == nil {
		return false
	}
	kvs := pv.pt.KVs()
	idx := -1
	existAsTag := false
	for i, kv := range kvs {
		if kv.Key == key {
			idx = i
			existAsTag = kv.IsTag
			break
		}
	}
	if existAsTag {
		asTag = true
	}
	if asTag && val.Kind != vm.KindString {
		val = vm.StringValue(vmValueToTagString(val))
	}
	if idx >= 0 {
		if updatePointFieldVM(kvs[idx], val, asTag) {
			return true
		}
		kvs[idx] = newPointFieldVM(key, val, asTag)
		return true
	}
	kvs = append(kvs, newPointFieldVM(key, val, asTag))
	pv.pt.PBPoint().Fields = kvs
	return true
}

// DeleteKey deletes key using O(1) slot access when key is in schema, or
// compacting underlying pt.KVs() cleanly for dynamic keys.
func (pv *PointView) DeleteKey(key string) {
	if slot, ok := pv.schema.Lookup(key); ok {
		pv.DeleteSlot(slot)
		return
	}
	if pv.pt == nil {
		return
	}
	kvs := pv.pt.KVs()
	found := false
	for i, kv := range kvs {
		if kv != nil && kv.Key == key {
			kvs[i] = nil
			found = true
			break
		}
	}
	if !found {
		return
	}
	pv.compactKVsAndRemap(kvs)
}

func (pv *PointView) compactKVsAndRemap(kvs point.KVs) {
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
		if c.kvIdx1 == 0 {
			continue
		}
		if c.kv != nil {
			idx := int(c.kvIdx1) - 1
			if idx >= len(kvs) {
				idx = len(kvs) - 1
			}
			for idx >= 0 && kvs[idx] != c.kv {
				idx--
			}
			if idx >= 0 {
				c.kvIdx1 = uint32(idx + 1)
			} else {
				c.kvIdx1 = 0
			}
		} else {
			// Dirty/deleted cell whose kv pointer was cleared: locate by schema key.
			key := pv.schema.names[i]
			idx := int(c.kvIdx1) - 1
			if idx >= len(kvs) {
				idx = len(kvs) - 1
			}
			for idx >= 0 && kvs[idx].Key != key {
				idx--
			}
			if idx >= 0 {
				c.kvIdx1 = uint32(idx + 1)
			} else {
				c.kvIdx1 = 0
			}
		}
	}
	pv.pt.PBPoint().Fields = kvs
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
	kv := pv.pt.KVs().Get(key)
	if kv == nil {
		return nil, ast.Nil, ErrKeyNotExist
	}
	v, dt := getVal(kv, false)
	return v, dt, nil
}

func (pv *PointView) GetRaw(key string) (any, ast.DType, error) {
	if slot, ok := pv.schema.Lookup(key); ok {
		c := &pv.cells[slot]
		if c.state == slotMissing || c.state == slotDeleted {
			return nil, ast.Nil, ErrKeyNotExist
		}
		if c.state == slotBound && c.kv != nil {
			v, dt := getVal(c.kv, true)
			return v, dt, nil
		}
		if c.hasVMVal {
			v, dt := vmValueToAny(c.vmVal)
			return v, dt, nil
		}
		if c.loaded {
			return c.val, c.dtype, nil
		}
		return nil, ast.Nil, nil
	}
	if pv.pt == nil {
		return nil, ast.Nil, ErrKeyNotExist
	}
	kv := pv.pt.KVs().Get(key)
	if kv == nil {
		return nil, ast.Nil, ErrKeyNotExist
	}
	v, dt := getVal(kv, true)
	return v, dt, nil
}

func (pv *PointView) Set(key string, value any, dtype ast.DType) bool {
	if slot, ok := pv.schema.Lookup(key); ok {
		pv.SetSlot(slot, value, dtype, false)
		return true
	}
	pv.setNonSchema(key, value, false)
	return true
}

func (pv *PointView) SetTag(key string, value any, dtype ast.DType) bool {
	if slot, ok := pv.schema.Lookup(key); ok {
		pv.SetSlot(slot, value, dtype, true)
		return true
	}
	pv.setNonSchema(key, value, true)
	return true
}

func (pv *PointView) setNonSchema(key string, v any, asTag bool) {
	if pv.pt == nil {
		return
	}
	kvs := pv.pt.KVs()
	idx := -1
	existAsTag := false
	for i, kv := range kvs {
		if kv.Key == key {
			idx = i
			existAsTag = kv.IsTag
			break
		}
	}
	if existAsTag {
		asTag = true
	}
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
		kvs[idx] = newPointField(key, v, asTag)
		return
	}
	kvs = append(kvs, newPointField(key, v, asTag))
	pv.pt.PBPoint().Fields = kvs
}

func (pv *PointView) Delete(key string) {
	pv.DeleteKey(key)
}

func (pv *PointView) RenameKey(from, to string) error {
	if from == to {
		return nil
	}
	fromSlot, fromInSchema := pv.schema.Lookup(from)
	toSlot, toInSchema := pv.schema.Lookup(to)

	if fromInSchema && toInSchema {
		fc := &pv.cells[fromSlot]
		if fc.state == slotMissing || fc.state == slotDeleted {
			return nil
		}
		// Copy value and tag status from `from` onto `to` (overwriting `to`'s previous tag flag).
		fromIsTag := fc.isTag
		tc := &pv.cells[toSlot]
		if tc.state != slotDirty && tc.state != slotDeleted {
			pv.dirtyList = append(pv.dirtyList, toSlot)
		}
		if fc.state == slotBound && fc.kv != nil {
			// Preserve original physical KV semantics for clean bound fields
			// (e.g. composite Field_A) even if GetSlotValue cached a vmVal.
			if _, isAny := fc.kv.Val.(*point.Field_A); isAny {
				v, dt := getVal(fc.kv, true)
				tc.val = v
				tc.vmVal = vm.Value{}
				tc.kv = nil
				tc.dtype = dt
				tc.isTag = fromIsTag
				tc.loaded = true
				tc.hasVMVal = false
				tc.state = slotDirty
			} else if fc.hasVMVal {
				tc.vmVal = fc.vmVal
				tc.val = nil
				tc.kv = nil
				tc.dtype = fc.vmVal.Kind.DType()
				tc.isTag = fromIsTag
				tc.loaded = false
				tc.hasVMVal = true
				tc.state = slotDirty
			} else {
				vmV := kvToVMValue(fc.kv)
				tc.vmVal = vmV
				tc.val = nil
				tc.kv = nil
				tc.dtype = vmV.Kind.DType()
				tc.isTag = fromIsTag
				tc.loaded = false
				tc.hasVMVal = true
				tc.state = slotDirty
			}
		} else if fc.hasVMVal {
			tc.vmVal = fc.vmVal
			tc.val = nil
			tc.kv = nil
			tc.dtype = fc.vmVal.Kind.DType()
			tc.isTag = fromIsTag
			tc.loaded = false
			tc.hasVMVal = true
			tc.state = slotDirty
		} else if fc.loaded {
			tc.val = fc.val
			tc.vmVal = vm.Value{}
			tc.kv = nil
			tc.dtype = fc.dtype
			tc.isTag = fromIsTag
			tc.loaded = true
			tc.hasVMVal = false
			tc.state = slotDirty
		} else if fc.kv != nil {
			// Lazily bound from pt.KVs() — copy via vmVal for scalars or GetRaw for composites.
			if _, isAny := fc.kv.Val.(*point.Field_A); isAny {
				v, dt := getVal(fc.kv, true)
				tc.val = v
				tc.vmVal = vm.Value{}
				tc.kv = nil
				tc.dtype = dt
				tc.isTag = fromIsTag
				tc.loaded = true
				tc.hasVMVal = false
				tc.state = slotDirty
			} else {
				vmV := kvToVMValue(fc.kv)
				tc.vmVal = vmV
				tc.val = nil
				tc.kv = nil
				tc.dtype = vmV.Kind.DType()
				tc.isTag = fromIsTag
				tc.loaded = false
				tc.hasVMVal = true
				tc.state = slotDirty
			}
		}
		pv.DeleteSlot(fromSlot)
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
	if fromInSchema {
		pv.cells[fromSlot] = slotCell{}
	}
	if toInSchema {
		pv.cells[toSlot] = slotCell{
			kv:     movedKV,
			kvIdx1: uint32(idxFrom + 1),
			isTag:  movedKV.IsTag,
			state:  slotBound,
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
	if kv := pv.pt.KVs().Get("time"); kv != nil {
		if v, _, err := pv.Get("time"); err == nil {
			if nanots, ok := v.(int64); ok && nanots != 0 {
				pv.SetTime(nanots)
			}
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

func (pv *PointView) Point() *point.Point {
	if len(pv.dirtyList) > 0 || pv.timeSet {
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
}

func (pv *PointView) SetPtWinPool(w *ptwindow.WindowPool) {
	if pv.owner != nil {
		pv.owner.SetPtWinPool(w)
		return
	}
	pv.ptWindowPool = w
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
		if v, ok := pv.ptWindowPool.Get(pv.winKeyVal[0], pv.winKeyVal[1]); ok {
			v.Hit()
		}
	}
}

func (pv *PointView) CallbackPtWinMove() (result []*point.Point) {
	if pv.owner != nil {
		pv.CommitPt()
		return pv.owner.CallbackPtWinMove()
	}
	if pv.ptWindowPool != nil && pv.ptWindowRegistered {
		if v, ok := pv.ptWindowPool.Get(pv.winKeyVal[0], pv.winKeyVal[1]); ok {
			if pv.Dropped() {
				result = v.Move(pv.Point())
			} else {
				result = v.Move(nil)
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
			if c.hasVMVal {
				if c.kvIdx1 > 0 && int(c.kvIdx1-1) < len(kvs) {
					idx := int(c.kvIdx1 - 1)
					if updatePointFieldVM(kvs[idx], c.vmVal, c.isTag) {
						c.kv = kvs[idx]
						c.state = slotBound
						continue
					}
					kv := newPointFieldVM(key, c.vmVal, c.isTag)
					kvs[idx] = kv
					c.kv = kv
					c.state = slotBound
					continue
				}
				kv := newPointFieldVM(key, c.vmVal, c.isTag)
				c.kvIdx1 = uint32(len(kvs) + 1)
				kvs = append(kvs, kv)
				c.kv = kv
				c.state = slotBound
				continue
			}

			v := c.val
			if c.isTag {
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
			kv := newPointField(key, v, c.isTag)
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
			c.state = slotMissing
		}
	}

	if hasDeletes {
		// Compact kvs in place and remap surviving cell kvIdx1 values so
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
			if c.state == slotBound && c.kv != nil && c.kvIdx1 > 0 {
				// Find compacted index of c.kv (at or before old c.kvIdx1-1).
				idx := int(c.kvIdx1 - 1)
				if idx >= len(kvs) {
					idx = len(kvs) - 1
				}
				for idx >= 0 && kvs[idx] != c.kv {
					idx--
				}
				if idx >= 0 {
					c.kvIdx1 = uint32(idx + 1)
				} else {
					c.kvIdx1 = 0
				}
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
