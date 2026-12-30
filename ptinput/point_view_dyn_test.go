// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package ptinput

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func collectKeyStrings(pv *PointView, tags, fields bool) []string {
	vals := pv.CollectKeys(tags, fields)
	out := make([]string, len(vals))
	for i, v := range vals {
		out[i] = v.Str
	}
	pv.ClearKeyBuf()
	return out
}

func committedKeyStrings(pt *point.Point, tags, fields bool) []string {
	var out []string
	for _, kv := range pt.KVs() {
		if kv.IsTag {
			if tags {
				if _, ok := kv.Val.(*point.Field_S); ok {
					out = append(out, kv.Key)
				}
			}
		} else if fields {
			out = append(out, kv.Key)
		}
	}
	return out
}

func TestPointViewDynamicCellsAndCollectKeys(t *testing.T) {
	schema := NewFieldSchema("message", "status", "static_tag", "static_del", "static_new")

	// Start with > baseKVMapThreshold (16) KVs so baseKVIdx map path is exercised too.
	var kvs point.KVs
	kvs = kvs.Add("message", "hello")
	kvs = kvs.AddTag("static_tag", "t0")
	kvs = kvs.AddTag("static_del", "gone")
	kvs = kvs.AddTag("dyn_tag_keep", "tk")
	kvs = kvs.AddTag("dyn_tag_del_readd", "td")
	for i := 0; i < 20; i++ {
		kvs = kvs.Add(fmt.Sprintf("base_f_%02d", i), int64(i))
	}
	pt := point.NewPoint("svc", kvs, point.DefaultLoggingOptions()...)

	pv := AcquirePointView()
	defer ReleasePointView(pv)
	pv.Bind(pt, point.Logging, schema)

	// Static mutations
	pv.SetSlotValue(1, vm.StringValue("info"), false)       // status
	pv.DeleteSlot(3)                                        // static_del
	pv.SetSlotValue(4, vm.StringValue("added_s"), true)     // static_new as tag

	// Dynamic mutations crossing dynIdxMapThreshold (8)
	for i := 0; i < 24; i++ {
		key := fmt.Sprintf("dyn_k_%02d", i)
		pv.SetVMValue(key, vm.StringValue(fmt.Sprintf("val_%02d", i)), false)
	}
	// Large dynamic string (> maxDynSlabStringBytes = 256)
	largeStr := strings.Repeat("x", 512)
	pv.SetVMValue("dyn_large_blob", vm.StringValue(largeStr), false)

	// Overwrite existing dynamic tag without delete -> preserves IsTag=true
	pv.SetVMValue("dyn_tag_keep", vm.IntValue(42), false)
	// Delete existing dynamic tag then re-add as field -> IsTag must become false
	pv.DeleteKey("dyn_tag_del_readd")
	_, exists := pv.GetVMValue("dyn_tag_del_readd")
	assert.False(t, exists)
	pv.SetVMValue("dyn_tag_del_readd", vm.StringValue("now_field"), false)

	// Transient dynamic key: set then deleted -> must not appear on Commit
	pv.SetVMValue("dyn_transient", vm.StringValue("temp"), false)
	vTmp, okTmp := pv.GetVMValue("dyn_transient")
	require.True(t, okTmp)
	assert.Equal(t, "temp", vTmp.Str)
	pv.DeleteKey("dyn_transient")
	_, okTmp = pv.GetVMValue("dyn_transient")
	assert.False(t, okTmp)

	// Delete an existing base dynamic field
	pv.DeleteKey("base_f_05")
	_, okDel := pv.GetVMValue("base_f_05")
	assert.False(t, okDel)

	// Non-VM Set/Get/GetRaw on dynamic key
	pv.Set("dyn_any_float", 3.14, ast.Float)
	gv, gdt, gerr := pv.Get("dyn_any_float")
	require.NoError(t, gerr)
	assert.Equal(t, ast.Float, gdt)
	assert.Equal(t, 3.14, gv)

	// CollectKeys BEFORE Commit must match committed KVs for all 4 (tags, fields) combos.
	beforeBoth := collectKeyStrings(pv, true, true)
	beforeTags := collectKeyStrings(pv, true, false)
	beforeFields := collectKeyStrings(pv, false, true)
	beforeNone := collectKeyStrings(pv, false, false)
	assert.Empty(t, beforeNone)

	// Commit and verify exact parity
	pv.Commit()
	outPt := pv.Point()

	afterBoth := committedKeyStrings(outPt, true, true)
	afterTags := committedKeyStrings(outPt, true, false)
	afterFields := committedKeyStrings(outPt, false, true)
	assert.Equal(t, afterBoth, beforeBoth)
	assert.Equal(t, afterTags, beforeTags)
	assert.Equal(t, afterFields, beforeFields)

	// Verify values & tag flags on committed point
	kvKeep := outPt.KVs().Get("dyn_tag_keep")
	require.NotNil(t, kvKeep)
	assert.True(t, kvKeep.IsTag, "overwriting existing tag must preserve IsTag")
	assert.Equal(t, "42", kvKeep.GetS())

	kvReadd := outPt.KVs().Get("dyn_tag_del_readd")
	require.NotNil(t, kvReadd)
	assert.False(t, kvReadd.IsTag, "deleting tag then re-adding as field must not inherit IsTag")
	assert.Equal(t, "now_field", kvReadd.GetS())

	assert.Nil(t, outPt.KVs().Get("dyn_transient"))
	assert.Nil(t, outPt.KVs().Get("base_f_05"))
	assert.Nil(t, outPt.KVs().Get("static_del"))

	kvLarge := outPt.KVs().Get("dyn_large_blob")
	require.NotNil(t, kvLarge)
	assert.Equal(t, largeStr, kvLarge.GetS())

	// Verify rebind clears all dyn state cleanly (zero cross-point leakage)
	pt2 := point.NewPoint("svc2", point.KVs{}.Add("message", "second"), point.DefaultLoggingOptions()...)
	pv.RebindBatchPoint(pt2)
	_, leaked := pv.GetVMValue("dyn_k_00")
	assert.False(t, leaked)
	keys2 := collectKeyStrings(pv, true, true)
	sort.Strings(keys2)
	assert.Equal(t, []string{"message", "status"}, keys2)
}

func TestPointViewDynamicRenameAndKeyTime(t *testing.T) {
	schema := NewFieldSchema("message")
	pt := point.NewPoint("svc", point.KVs{}.Add("message", "m"), point.DefaultLoggingOptions()...)

	pv := AcquirePointView()
	defer ReleasePointView(pv)
	pv.Bind(pt, point.Logging, schema)

	pv.SetVMValue("dyn_src", vm.StringValue("moved"), false)
	pv.SetVMValue("time", vm.IntValue(1792582819099000000), false)

	require.NoError(t, pv.RenameKey("dyn_src", "dyn_dst"))
	pv.KeyTime2Time()
	pv.Commit()

	assert.Nil(t, pt.KVs().Get("dyn_src"))
	require.NotNil(t, pt.KVs().Get("dyn_dst"))
	assert.Equal(t, "moved", pt.KVs().Get("dyn_dst").GetS())
	assert.Nil(t, pt.KVs().Get("time"))
	assert.Equal(t, int64(1792582819099000000), pt.Time().UnixNano())
}

func TestPointViewRenameKeyInvalidatesBaseKVIdx(t *testing.T) {
	makeWidePt := func() *point.Point {
		kvs := make(point.KVs, 0, 20)
		for i := 0; i < 20; i++ {
			kvs = kvs.Add(fmt.Sprintf("f%02d", i), fmt.Sprintf("val%02d", i))
		}
		return point.NewPoint("svc", kvs, point.DefaultLoggingOptions()...)
	}
	schema := NewFieldSchema("unrelated_schema_key")

	t.Run("overwrite_existing_target_compacts_without_panic", func(t *testing.T) {
		pt := makeWidePt()
		pv := AcquirePointView()
		defer ReleasePointView(pv)
		pv.Bind(pt, point.Logging, schema)

		// Read-only access builds baseKVIdx (> baseKVMapThreshold=16 fields).
		v0, ok := pv.GetVMValue("f00")
		require.True(t, ok)
		assert.Equal(t, "val00", v0.Str)
		require.True(t, pv.baseKVBuilt)

		// Rename over an existing key triggers compactKVsAndRemap when Commit() is a no-op.
		require.NoError(t, pv.RenameKey("f00", "f01"))
		assert.False(t, pv.baseKVBuilt)

		_, okOld := pv.GetVMValue("f00")
		assert.False(t, okOld, "renamed source key must not remain visible via stale baseKVIdx")

		vNew, okNew := pv.GetVMValue("f01")
		require.True(t, okNew)
		assert.Equal(t, "val00", vNew.Str)

		// Reading the former highest-index key must not panic out of range.
		for i := 2; i < 20; i++ {
			k := fmt.Sprintf("f%02d", i)
			v, ok := pv.GetVMValue(k)
			require.True(t, ok, "key %s should exist", k)
			assert.Equal(t, fmt.Sprintf("val%02d", i), v.Str)
		}
	})

	t.Run("rename_to_new_key_updates_lookup", func(t *testing.T) {
		pt := makeWidePt()
		pv := AcquirePointView()
		defer ReleasePointView(pv)
		pv.Bind(pt, point.Logging, schema)

		_, ok := pv.GetVMValue("f02")
		require.True(t, ok)
		require.True(t, pv.baseKVBuilt)

		require.NoError(t, pv.RenameKey("f02", "brand_new"))
		assert.False(t, pv.baseKVBuilt)

		_, okOld := pv.GetVMValue("f02")
		assert.False(t, okOld)

		vNew, okNew := pv.GetVMValue("brand_new")
		require.True(t, okNew)
		assert.Equal(t, "val02", vNew.Str)
	})
}

func TestPointViewOversizedDynMapsEvictedOnCommitAndReset(t *testing.T) {
	const wideFields = maxPooledDynIdx + 88 // 600 > maxPooledDynIdx (512)
	kvs := make(point.KVs, 0, wideFields)
	for i := 0; i < wideFields; i++ {
		kvs = kvs.Add(fmt.Sprintf("k%04d", i), int64(i))
	}
	pt := point.NewPoint("svc", kvs, point.DefaultLoggingOptions()...)
	schema := NewFieldSchema("unrelated")

	pv := AcquirePointView()
	defer ReleasePointView(pv)
	pv.Bind(pt, point.Logging, schema)

	for i := 0; i < wideFields; i++ {
		_, ok := pv.GetVMValue(fmt.Sprintf("k%04d", i))
		require.True(t, ok)
		pv.SetVMValue(fmt.Sprintf("d%04d", i), vm.IntValue(int64(i)), false)
	}
	require.Greater(t, len(pv.baseKVIdx), maxPooledDynIdx)
	require.Greater(t, len(pv.dynIdx), maxPooledDynIdx)

	pv.Commit()
	assert.Nil(t, pv.baseKVIdx, "oversized baseKVIdx must be released instead of retained after Commit")
	assert.Nil(t, pv.dynIdx, "oversized dynIdx must be released instead of retained after Commit")
	assert.False(t, pv.baseKVBuilt)

	pv.Reset()
	assert.Nil(t, pv.baseKVIdx)
	assert.Nil(t, pv.dynIdx)
	assert.Zero(t, cap(pv.dynCells))
}
