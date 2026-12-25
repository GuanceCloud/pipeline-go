// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package plmap

import (
	"testing"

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
