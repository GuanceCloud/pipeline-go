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
