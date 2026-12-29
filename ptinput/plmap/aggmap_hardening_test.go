// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package plmap

import (
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAggMapTagTupleBoundaryNoCollision(t *testing.T) {
	var uploaded []*point.Point
	bkt := NewAggBkt(func(_ point.Category, _ string, d any) error {
		uploaded = append(uploaded, d.([]*point.Point)...)
		return nil
	}, nil)

	bkt.CreateBucket(point.Metric, "tuple_test", 0, 0, false, nil)
	b, ok := bkt.GetBucket(point.Metric, "tuple_test")
	require.True(t, ok)

	// Distinct tag value tuples whose raw concatenation is identical ("abc").
	require.True(t, b.AddMetric("val", "sum", []string{"region", "host"}, []string{"ab", "c"}, int64(10)))
	require.True(t, b.AddMetric("val", "sum", []string{"region", "host"}, []string{"a", "bc"}, int64(20)))

	// Distinct tag name tuples whose raw concatenation is also identical ("abc").
	require.True(t, b.AddMetric("val", "sum", []string{"ab", "c"}, []string{"v1", "v2"}, int64(100)))
	require.True(t, b.AddMetric("val", "sum", []string{"a", "bc"}, []string{"v1", "v2"}, int64(200)))

	bkt.StopAllBukScanner()
	require.Len(t, uploaded, 4, "distinct tag tuples must never collide or merge")

	seen := map[string]float64{}
	for _, pt := range uploaded {
		tags := pt.MapTags()
		v := pt.Get("val")
		key := tags["region"] + "|" + tags["host"] + "|" + tags["ab"] + "|" + tags["c"] + "|" + tags["a"] + "|" + tags["bc"]
		switch n := v.(type) {
		case float64:
			seen[key] = n
		case int64:
			seen[key] = float64(n)
		}
	}
	assert.Equal(t, float64(10), seen["ab|c||||"])
	assert.Equal(t, float64(20), seen["a|bc||||"])
	assert.Equal(t, float64(100), seen["||v1|v2||"])
	assert.Equal(t, float64(200), seen["||||v1|v2"])
}

func TestAggMapInvalidActionNoLeakAndIntervalResetsCount(t *testing.T) {
	var uploads int
	var uploaded []*point.Point
	bkt := NewAggBkt(func(_ point.Category, _ string, d any) error {
		uploads++
		uploaded = append(uploaded, d.([]*point.Point)...)
		return nil
	}, nil)

	// 1) Invalid action must not insert empty groups or produce fieldless points.
	bkt.CreateBucket(point.Metric, "invalid_act", 0, 0, true, nil)
	bInvalid, ok := bkt.GetBucket(point.Metric, "invalid_act")
	require.True(t, ok)
	for i := 0; i < 10; i++ {
		assert.False(t, bInvalid.AddMetric("val", "unsupported_op", []string{"host"}, []string{"h" + string(rune('0'+i))}, int64(1)))
	}
	bInvalid.Lock()
	assert.Empty(t, bInvalid.groups)
	bInvalid.Unlock()

	// 2) Interval flush (endAgg) with keepValue=false must reset curCount so next single metric does not trip countLimit.
	bkt.CreateBucket(point.Metric, "count_reset", 0, 5, false, nil)
	bReset, ok := bkt.GetBucket(point.Metric, "count_reset")
	require.True(t, ok)
	for i := 0; i < 4; i++ {
		require.True(t, bReset.AddMetric("val", "sum", []string{"host"}, []string{"h1"}, int64(1)))
	}
	bReset.Lock()
	pts := endAgg(bReset)
	assert.Equal(t, 0, bReset.curCount, "endAgg with keepValue=false must reset curCount")
	bReset.Unlock()
	require.Len(t, pts, 1)

	// Adding 1 more metric in the new window must NOT immediately trigger a count=5 flush.
	uploadsBefore := uploads
	require.True(t, bReset.AddMetric("val", "sum", []string{"host"}, []string{"h1"}, int64(7)))
	assert.Equal(t, uploadsBefore, uploads)

	bkt.StopAllBukScanner()
	assert.NotEmpty(t, uploaded)
}

func TestAggMapBoundedBucketsCardinalityAndMinInterval(t *testing.T) {
	var uploaded []*point.Point
	bkt := NewAggBkt(func(_ point.Category, _ string, d any) error {
		uploaded = append(uploaded, d.([]*point.Point)...)
		return nil
	}, nil)
	bkt.SetLimits(2, 3)

	// Bucket limit caps newly created buckets at 2.
	bkt.CreateBucket(point.Metric, "b1", 1*time.Millisecond, 0, false, nil)
	bkt.CreateBucket(point.Metric, "b2", 0, 0, false, nil)
	bkt.CreateBucket(point.Metric, "b3", 0, 0, false, nil)

	b1, ok1 := bkt.GetBucket(point.Metric, "b1")
	_, ok2 := bkt.GetBucket(point.Metric, "b2")
	_, ok3 := bkt.GetBucket(point.Metric, "b3")
	require.True(t, ok1)
	require.True(t, ok2)
	require.False(t, ok3, "third bucket must be rejected by maxBuckets=2")
	assert.Equal(t, MinAggInterval, b1.interval, "sub-minimum positive interval must be clamped to MinAggInterval")

	// Cardinality limit caps distinct tag-value series at 3 while still updating existing series.
	require.True(t, b1.AddMetric("v", "sum", []string{"id"}, []string{"s1"}, int64(10)))
	require.True(t, b1.AddMetric("v", "sum", []string{"id"}, []string{"s2"}, int64(20)))
	require.True(t, b1.AddMetric("v", "sum", []string{"id"}, []string{"s3"}, int64(30)))
	assert.False(t, b1.AddMetric("v", "sum", []string{"id"}, []string{"s4"}, int64(40)), "4th distinct series must be rejected")
	// Existing series s1 must still accept updates even at cap!
	require.True(t, b1.AddMetric("v", "sum", []string{"id"}, []string{"s1"}, int64(5)))

	// After endAgg flush (keepValue=false), series counter resets cleanly.
	b1.Lock()
	pts := endAgg(b1)
	assert.Equal(t, 0, b1.seriesCount)
	assert.Equal(t, 0, b1.groupCount)
	b1.Unlock()
	require.Len(t, pts, 3)

	// New series accepted again after flush.
	require.True(t, b1.AddMetric("v", "sum", []string{"id"}, []string{"s4"}, int64(40)))

	bkt.StopAllBukScanner()
	assert.NotEmpty(t, uploaded)
}
