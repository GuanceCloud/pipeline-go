// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package ptinput

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPointViewSlotOpsCommitPrefixAndBatch(t *testing.T) {
	schema := NewFieldSchema("_", "status_code", "service", "level", "obsolete", "env")
	slotMsg, _ := schema.Lookup("message")
	slotCode, _ := schema.Lookup("status_code")
	slotLevel, _ := schema.Lookup("level")
	slotObs, _ := schema.Lookup("obsolete")
	slotEnv, _ := schema.Lookup("env")

	makePt := func(code int64) *point.Point {
		kvs := point.NewKVs(map[string]any{
			"message":     "GET /health",
			"status_code": code,
			"obsolete":    "remove-me",
		})
		kvs = kvs.SetTag("service", "api")
		return point.NewPoint("nginx", kvs, point.WithTime(time.Unix(1700000000, 0)))
	}

	pts := []*point.Point{makePt(503), makePt(200), makePt(404)}

	res := RunBatch(pts, point.Logging, schema, func(pv *PointView) error {
		msg, dt, ok := pv.GetSlot(slotMsg)
		require.True(t, ok)
		require.Equal(t, ast.String, dt)
		require.Equal(t, "GET /health", msg)

		code, _, ok := pv.GetSlot(slotCode)
		require.True(t, ok)
		pv.DeleteSlot(slotObs)
		pv.SetSlot(slotEnv, "prod", ast.String, true)

		switch code.(int64) {
		case 503:
			pv.SetSlot(slotLevel, "error", ast.String, false)
			// Simulate partial error after mutation: CommitPrefixError must preserve level & env.
			return errors.New("downstream error")
		case 200:
			pv.MarkDrop(true)
			return nil
		default:
			pv.SetSlot(slotLevel, "warn", ast.String, false)
			return nil
		}
	})

	assert.Equal(t, 3, res.Processed)
	assert.Equal(t, 1, res.Dropped)
	assert.Equal(t, 1, res.Errors)
	require.Len(t, res.Kept, 2)

	// Point 0 (errored) kept its prefix writes (level=error, env tag=prod, obsolete deleted).
	assert.Equal(t, "error", res.Kept[0].Get("level"))
	assert.Equal(t, "prod", res.Kept[0].GetTag("env"))
	assert.Nil(t, res.Kept[0].KVs().Get("obsolete"))

	// Point 2 (kept) got level=warn and tag env=prod.
	assert.Equal(t, "warn", res.Kept[1].Get("level"))
	assert.Equal(t, "prod", res.Kept[1].GetTag("env"))
	assert.Nil(t, res.Kept[1].KVs().Get("obsolete"))
}

func TestPointViewDeleteResetTagAndMultiCommit(t *testing.T) {
	schema := NewFieldSchema("a", "b", "c")
	slotA, _ := schema.Lookup("a")
	slotB, _ := schema.Lookup("b")
	slotC, _ := schema.Lookup("c")

	kvs := point.NewKVs(map[string]any{"b": "val_b", "c": "val_c"})
	kvs = kvs.SetTag("a", "tag_a")
	pt := point.NewPoint("test", kvs, point.WithTime(time.Unix(1700000000, 0)))

	pv := AcquirePointView()
	defer ReleasePointView(pv)
	pv.Bind(pt, point.Logging, schema)

	// Delete tag "a" and recreate as non-tag field; delete "b" to compact KVs.
	pv.DeleteSlot(slotA)
	pv.SetSlot(slotA, "field_a", ast.String, false)
	pv.DeleteSlot(slotB)
	pv.Commit()

	assert.Equal(t, "field_a", pt.Get("a"))
	assert.False(t, pt.KVs().Get("a").IsTag, "deleted tag recreated as field must not retain isTag")
	assert.Nil(t, pt.KVs().Get("b"))
	assert.Equal(t, "val_c", pt.Get("c"))

	// Second mutation + Commit after compaction must still target "c" accurately.
	pv.SetSlot(slotC, "updated_c", ast.String, false)
	pv.SetSlot(slotA, "field_a_v2", ast.String, false)
	pv.Commit()

	assert.Equal(t, "updated_c", pt.Get("c"))
	assert.Equal(t, "field_a_v2", pt.Get("a"))
	assert.Nil(t, pt.KVs().Get("b"))
}

func makeWideBenchmarkPoint(numFields int) *point.Point {
	fields := make(map[string]any, numFields+3)
	for i := 0; i < numFields; i++ {
		fields["f_"+strconv.Itoa(i)] = int64(i)
	}
	fields["message"] = "request processed"
	fields["status_code"] = int64(503)
	fields["latency_ms"] = int64(42)
	return point.NewPoint("wide", point.NewKVs(fields), point.WithTime(time.Unix(1700000000, 0)))
}

func BenchmarkWidePoint100_LegacyPt(b *testing.B) {
	pt := makeWideBenchmarkPoint(100)
	baseKVs := append(point.KVs(nil), pt.KVs()...)
	work := make(point.KVs, len(baseKVs), len(baseKVs)+4)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		work = work[:len(baseKVs)]
		copy(work, baseKVs)
		pt.PBPoint().Fields = work
		plpt := PtWrap(point.Logging, pt)
		for r := 0; r < 4; r++ {
			_, _, _ = plpt.Get("status_code")
			_, _, _ = plpt.Get("latency_ms")
		}
		plpt.Set("level", "error", ast.String)
		plpt.Set("status_code", int64(500), ast.Int)
		plpt.SetTag("env", "prod", ast.String)
	}
}

func BenchmarkWidePoint100_PointView(b *testing.B) {
	pt := makeWideBenchmarkPoint(100)
	baseKVs := append(point.KVs(nil), pt.KVs()...)
	work := make(point.KVs, len(baseKVs), len(baseKVs)+4)
	schema := NewFieldSchema("status_code", "latency_ms", "level", "env")
	slotCode, _ := schema.Lookup("status_code")
	slotLat, _ := schema.Lookup("latency_ms")
	slotLevel, _ := schema.Lookup("level")
	slotEnv, _ := schema.Lookup("env")

	pv := AcquirePointView()
	defer ReleasePointView(pv)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		work = work[:len(baseKVs)]
		copy(work, baseKVs)
		pt.PBPoint().Fields = work
		pv.Bind(pt, point.Logging, schema)
		for r := 0; r < 4; r++ {
			_, _, _ = pv.GetSlot(slotCode)
			_, _, _ = pv.GetSlot(slotLat)
		}
		pv.SetSlot(slotLevel, "error", ast.String, false)
		pv.SetSlot(slotCode, int64(500), ast.Int, false)
		pv.SetSlot(slotEnv, "prod", ast.String, true)
		pv.Commit()
	}
}

func TestPointViewJSONDepthCacheLifecycle(t *testing.T) {
	pv := AcquirePointView()
	defer ReleasePointView(pv)

	schema := NewFieldSchema("message")
	pt1 := point.NewPoint("test", point.NewKVs(map[string]any{"message": `{"a":{"b":1}}`}))
	pt2 := point.NewPoint("test", point.NewKVs(map[string]any{"message": `{"a":{"b":1}}`}))
	pv.Bind(pt1, point.Logging, schema)

	_, _, hit := pv.CachedJSONDepth(`{"a":{"b":1}}`)
	assert.False(t, hit)

	pv.CacheJSONDepth(`{"a":{"b":1}}`, 2, true)
	depth, ok, hit := pv.CachedJSONDepth(`{"a":{"b":1}}`)
	assert.True(t, hit)
	assert.True(t, ok)
	assert.Equal(t, 2, depth)

	_, _, hitOther := pv.CachedJSONDepth(`{"x":1}`)
	assert.False(t, hitOther)

	// Re-binding a new point must invalidate cached depth.
	pv.Bind(pt2, point.Logging, schema)
	_, _, hitAfterRebind := pv.CachedJSONDepth(`{"a":{"b":1}}`)
	assert.False(t, hitAfterRebind)

	// Negative (depth exceeded) result must also be cached and cleared on Reset.
	pv.CacheJSONDepth(`[[[`, 101, false)
	depth, ok, hit = pv.CachedJSONDepth(`[[[`)
	assert.True(t, hit)
	assert.False(t, ok)
	assert.Equal(t, 101, depth)

	pv.Reset()
	_, _, hitAfterReset := pv.CachedJSONDepth(`[[[`)
	assert.False(t, hitAfterReset)
}
