// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package ptinput

import (
	"fmt"
	"math"
	"testing"
	"unsafe"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPointViewCompositeReadBeforeRenameMatchesLegacy(t *testing.T) {
	arr, err := point.NewAnyArray("x", "y")
	require.NoError(t, err)

	mkPoint := func() *point.Point {
		kvs := point.KVs{
			point.NewKV("a", arr),
			point.NewKV("message", "hello"),
		}
		return point.NewPoint("m", kvs, point.DefaultLoggingOptions()...)
	}

	// Legacy Pt path.
	legacyRaw := mkPoint()
	legacyPt := PtWrap(point.Logging, legacyRaw)
	_, _, err = legacyPt.Get("a")
	require.NoError(t, err)
	require.NoError(t, legacyPt.RenameKey("a", "b"))

	// PointView path: read via GetSlotValue before RenameKey.
	pvRaw := mkPoint()
	schema := NewFieldSchema("a", "b", "message")
	pv := AcquirePointView()
	defer ReleasePointView(pv)
	pv.Bind(pvRaw, point.Logging, schema)

	slotA, ok := schema.Lookup("a")
	require.True(t, ok)
	_, ok = pv.GetSlotValue(slotA)
	require.True(t, ok)

	require.NoError(t, pv.RenameKey("a", "b"))
	pv.Commit()

	// Both must have moved "a" -> "b" preserving physical composite Field_A.
	assert.Nil(t, legacyRaw.Get("a"))
	assert.Nil(t, pvRaw.Get("a"))
	assert.Equal(t, legacyRaw.Get("b"), pvRaw.Get("b"))
	_, legacyIsAny := legacyRaw.KVs().Get("b").Val.(*point.Field_A)
	_, pvIsAny := pvRaw.KVs().Get("b").Val.(*point.Field_A)
	assert.True(t, legacyIsAny)
	assert.True(t, pvIsAny, "PointView rename after GetSlotValue must preserve Field_A composite type")
}

func TestFieldSchemaUint16CapGuard(t *testing.T) {
	// Ensure constructing an oversized schema caps cleanly at math.MaxUint16 without overflow.
	names := make([]string, 65600)
	for i := range names {
		names[i] = fmt.Sprintf("k%d", i)
	}
	fs := NewFieldSchema(names...)
	assert.Equal(t, 65535, fs.Len())
	_, ok := fs.Lookup("k0")
	assert.True(t, ok)
	_, ok = fs.Lookup("k65599")
	assert.False(t, ok)
}

func TestPointViewCompositeRenameReadBeforeCommitAndChainedRename(t *testing.T) {
	arr, err := point.NewAnyArray("x", "y")
	require.NoError(t, err)

	mkPoint := func() *point.Point {
		kvs := point.KVs{
			point.NewKV("a", arr),
			point.NewKV("bin", []byte{0xff, 0x00, 0x7f}),
			point.NewKV("u64", uint64(math.MaxUint64)),
		}
		return point.NewPoint("m", kvs, point.DefaultLoggingOptions()...)
	}

	// 1) Read destination via GetSlotValue after RenameKey before Commit must NOT corrupt Field_A.
	pt1 := mkPoint()
	schema := NewFieldSchema("a", "b", "c", "bin", "bin2", "u64", "u64_2")
	pv := AcquirePointView()
	defer ReleasePointView(pv)
	pv.Bind(pt1, point.Logging, schema)

	slotB, _ := schema.Lookup("b")
	slotBin2, _ := schema.Lookup("bin2")
	slotU64_2, _ := schema.Lookup("u64_2")

	require.NoError(t, pv.RenameKey("a", "b"))
	_, ok := pv.GetSlotValue(slotB)
	require.True(t, ok)
	require.NoError(t, pv.RenameKey("b", "c"))

	require.NoError(t, pv.RenameKey("bin", "bin2"))
	_, _ = pv.GetSlotValue(slotBin2)

	require.NoError(t, pv.RenameKey("u64", "u64_2"))
	_, _ = pv.GetSlotValue(slotU64_2)

	// Out-of-range SetSlot / SetSlotValue must not panic.
	pv.SetSlot(999, "ignored", ast.String, false)
	pv.SetSlotValue(999, vm.StringValue("ignored"), false)

	pv.Commit()

	assert.Nil(t, pt1.KVs().Get("a"))
	assert.Nil(t, pt1.KVs().Get("b"))
	require.NotNil(t, pt1.KVs().Get("c"))
	_, isAny := pt1.KVs().Get("c").Val.(*point.Field_A)
	assert.True(t, isAny, "chained rename + GetSlotValue before Commit must preserve Field_A")

	require.NotNil(t, pt1.KVs().Get("bin2"))
	fd, isBytes := pt1.KVs().Get("bin2").Val.(*point.Field_D)
	require.True(t, isBytes, "rename must preserve Field_D binary bytes")
	assert.Equal(t, []byte{0xff, 0x00, 0x7f}, fd.D)

	require.NotNil(t, pt1.KVs().Get("u64_2"))
	fu, isUint := pt1.KVs().Get("u64_2").Val.(*point.Field_U)
	require.True(t, isUint, "rename must preserve Field_U uint64")
	assert.Equal(t, uint64(math.MaxUint64), fu.U)

	// 2) SetSlot composite followed by GetSlotValue before Commit must also preserve Field_A.
	pt2 := point.NewPoint("m", point.KVs{point.NewKV("x", "init")}, point.DefaultLoggingOptions()...)
	s2 := NewFieldSchema("x")
	pv.Bind(pt2, point.Logging, s2)
	pv.SetSlot(0, map[string]any{"k": int64(1)}, ast.Map, false)
	_, ok = pv.GetSlotValue(0)
	require.True(t, ok)
	pv.Commit()
	_, isAny2 := pt2.KVs().Get("x").Val.(*point.Field_A)
	assert.True(t, isAny2, "SetSlot composite + GetSlotValue before Commit must preserve Field_A")
}

func TestPointViewLinearDeletionRemap(t *testing.T) {
	const total = 256
	names := make([]string, total)
	kvs := make(point.KVs, total)
	for i := 0; i < total; i++ {
		names[i] = fmt.Sprintf("f_%03d", i)
		kvs[i] = point.NewKV(names[i], int64(i))
	}
	pt := point.NewPoint("m", kvs)
	schema := NewFieldSchema(names...)
	pv := AcquirePointView()
	defer ReleasePointView(pv)
	pv.Bind(pt, point.Logging, schema)

	for i := 0; i < total/2; i++ {
		pv.DeleteSlot(FieldSlot(i))
	}
	pv.Commit()

	// Mutate surviving slots after compaction to verify kvIdx1 remapping accuracy.
	for i := total / 2; i < total; i++ {
		pv.SetSlotValue(FieldSlot(i), vm.IntValue(int64(i*10)), false)
	}
	pv.Commit()

	assert.Len(t, pt.KVs(), total/2)
	for i := 0; i < total/2; i++ {
		assert.Nil(t, pt.KVs().Get(names[i]))
	}
	for i := total / 2; i < total; i++ {
		assert.Equal(t, int64(i*10), pt.Get(names[i]))
	}
}

func TestPointViewSlotCellCacheLineSize(t *testing.T) {
	assert.LessOrEqual(t, unsafe.Sizeof(slotCell{}), uintptr(64), "slotCell should fit in a single 64-byte cache line")
}

func TestPointViewCommitSlabAndPointPoolParity(t *testing.T) {
	schema := NewFieldSchema("message", "s1", "s2", "s3", "i1", "i2", "f1", "b1", "tag1", "nilf", "old", "ren_src", "ren_dst")
	slotS1, _ := schema.Lookup("s1")
	slotS2, _ := schema.Lookup("s2")
	slotS3, _ := schema.Lookup("s3")
	slotI1, _ := schema.Lookup("i1")
	slotI2, _ := schema.Lookup("i2")
	slotF1, _ := schema.Lookup("f1")
	slotB1, _ := schema.Lookup("b1")
	slotTag1, _ := schema.Lookup("tag1")
	slotNilF, _ := schema.Lookup("nilf")
	slotOld, _ := schema.Lookup("old")
	slotRenSrc, _ := schema.Lookup("ren_src")
	slotRenDst, _ := schema.Lookup("ren_dst")

	runScenario := func() *point.Point {
		kvs := point.KVs{
			point.NewKV("message", "hello"),
			point.NewKV("s1", int64(1)), // type change: int -> string
			point.NewKV("i1", int64(10)),
			point.NewKV("old", "delete-me"),
			point.NewKV("ren_src", uint64(math.MaxUint64)),
		}
		pt := point.NewPoint("m", kvs)
		pv := AcquirePointView()
		defer ReleasePointView(pv)

		pv.PrepareBatch(point.Logging, schema, nil, nil, nil, nil, nil)
		pv.RebindBatchPoint(pt)

		pv.SetSlotValue(slotS1, vm.StringValue("changed_type"), false)
		pv.SetSlotValue(slotS2, vm.StringValue("str2"), false)
		pv.SetSlotValue(slotS3, vm.StringValue("str3"), false)
		pv.SetSlotValue(slotI1, vm.IntValue(42), false)
		pv.SetSlotValue(slotI2, vm.IntValue(99), false)
		pv.SetSlotValue(slotF1, vm.FloatValue(3.5), false)
		pv.SetSlotValue(slotB1, vm.BoolValue(true), false)
		pv.SetSlotValue(slotTag1, vm.IntValue(777), true)
		pv.SetSlotValue(slotNilF, vm.NilValue(), false)
		pv.DeleteSlot(slotOld)
		pv.RenameSlot(slotRenSrc, slotRenDst)
		pv.Commit()
		return pt
	}

	// Default (no PointPool -> slab allocation path).
	ptSlab := runScenario()

	// With active PointPool -> pooled KV fallback path.
	pool := point.NewReservedCapPointPool(128)
	point.SetPointPool(pool)
	defer point.ClearPointPool()
	ptPool := runScenario()

	for _, pt := range []*point.Point{ptSlab, ptPool} {
		assert.Equal(t, "hello", pt.Get("message"))
		assert.Equal(t, "changed_type", pt.Get("s1"))
		assert.Equal(t, "str2", pt.Get("s2"))
		assert.Equal(t, "str3", pt.Get("s3"))
		assert.Equal(t, int64(42), pt.Get("i1"))
		assert.Equal(t, int64(99), pt.Get("i2"))
		assert.Equal(t, float64(3.5), pt.Get("f1"))
		assert.Equal(t, true, pt.Get("b1"))
		assert.Equal(t, "777", pt.GetTag("tag1"))
		assert.Nil(t, pt.KVs().Get("old"))
		assert.Nil(t, pt.KVs().Get("ren_src"))
		require.NotNil(t, pt.KVs().Get("ren_dst"))
		fu, ok := pt.KVs().Get("ren_dst").Val.(*point.Field_U)
		require.True(t, ok, "RenameSlot must preserve Field_U")
		assert.Equal(t, uint64(math.MaxUint64), fu.U)
	}
}

func TestPointViewPrepareBatchEnvMutatedGuard(t *testing.T) {
	schema := NewFieldSchema("message")
	pv := AcquirePointView()
	defer ReleasePointView(pv)

	pv.PrepareBatch(point.Logging, schema, nil, nil, nil, nil, nil)
	assert.False(t, pv.EnvMutated())

	pv.SetIPDB(nil)
	assert.True(t, pv.EnvMutated())

	pv.PrepareBatch(point.Logging, schema, nil, nil, nil, nil, nil)
	assert.False(t, pv.EnvMutated())

	pv.SetCache(nil)
	assert.True(t, pv.EnvMutated())
}

func TestPointViewRenameSlotNoScalarAliasingAndCanUpdateInvariant(t *testing.T) {
	// 1) canUpdatePointFieldVM must match updatePointFieldVM strictly: non-string
	// vm.Value with asTag=true must return false to avoid slab undercounting.
	tagKV := point.NewKV("t", "old")
	tagKV.IsTag = true
	assert.False(t, canUpdatePointFieldVM(tagKV, vm.IntValue(42), true))
	assert.False(t, updatePointFieldVM(tagKV, vm.IntValue(42), true))
	assert.True(t, canUpdatePointFieldVM(tagKV, vm.StringValue("new"), true))

	// 2) RenameSlot + SetSlotValue(fromSlot) must never alias Field_S/I/F/B (both
	// with and without PointPool).
	runCase := func(t *testing.T) {
		schema := NewFieldSchema("s", "s_out", "i", "i_out", "f", "f_out", "b", "b_out", "t", "t_out")
		kvs := point.KVs{
			point.NewKV("s", "orig_s"),
			point.NewKV("i", int64(11)),
			point.NewKV("f", float64(2.5)),
			point.NewKV("b", true),
		}
		kvs = kvs.SetTag("t", "orig_tag")
		pt := point.NewPoint("m", kvs)

		pv := AcquirePointView()
		defer ReleasePointView(pv)
		pv.Bind(pt, point.Logging, schema)

		slot := func(name string) FieldSlot {
			s, ok := schema.Lookup(name)
			require.True(t, ok)
			return s
		}

		pv.RenameSlot(slot("s"), slot("s_out"))
		pv.SetSlotValue(slot("s"), vm.StringValue("clobber_s"), false)

		pv.RenameSlot(slot("i"), slot("i_out"))
		pv.SetSlotValue(slot("i"), vm.IntValue(999), false)

		pv.RenameSlot(slot("f"), slot("f_out"))
		pv.SetSlotValue(slot("f"), vm.FloatValue(99.5), false)

		pv.RenameSlot(slot("b"), slot("b_out"))
		pv.SetSlotValue(slot("b"), vm.BoolValue(false), false)

		pv.RenameSlot(slot("t"), slot("t_out"))
		pv.SetSlotValue(slot("t"), vm.StringValue("clobber_tag"), true)

		pv.Commit()

		assert.Equal(t, "orig_s", pt.Get("s_out"))
		assert.Equal(t, "clobber_s", pt.Get("s"))
		assert.Equal(t, int64(11), pt.Get("i_out"))
		assert.Equal(t, int64(999), pt.Get("i"))
		assert.Equal(t, float64(2.5), pt.Get("f_out"))
		assert.Equal(t, float64(99.5), pt.Get("f"))
		assert.Equal(t, true, pt.Get("b_out"))
		assert.Equal(t, false, pt.Get("b"))
		assert.Equal(t, "orig_tag", pt.GetTag("t_out"))
		assert.Equal(t, "clobber_tag", pt.GetTag("t"))
	}

	t.Run("no_point_pool", runCase)
	t.Run("with_point_pool", func(t *testing.T) {
		pool := point.NewReservedCapPointPool(128)
		point.SetPointPool(pool)
		defer point.ClearPointPool()
		runCase(t)
	})
}
