// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package plmap

import (
	"sync"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAggBuckets(t *testing.T) {
	ptsLi := map[string][]*point.Point{}
	var fn UploadFunc = func(cat point.Category, n string, d any) error {
		ptsLi[n] = append(ptsLi[n], d.([]*point.Point)...)
		return nil
	}

	buks := NewAggBkt(fn, nil)
	buks.CreateBucket(point.Metric, "bucket_a", time.Second*5, 0, false, nil)
	buks.CreateBucket(point.Metric, "bucket_a", time.Second, 0, false, nil)
	buks.CreateBucket(point.Metric, "bucket_a", time.Second, 0, false, nil)
	buks.CreateBucket(point.Metric, "bucket_b", time.Second, 0, false, nil)

	v, ok := buks.GetBucket(point.Metric, "bucket_a")
	assert.NotEqual(t, nil, v)
	assert.Equal(t, true, ok)

	if v, ok := buks.GetBucket(point.Metric, "bucket_b"); ok {
		assert.NotEqual(t, nil, v)
		v.stopScan()
	} else {
		assert.Equal(t, true, ok)
	}
	v.AddMetric("f1", "avg", []string{"t1"}, []string{"t1_val"}, 1)
	v.AddMetric("f1", "avg", []string{"t1"}, []string{"t1_val"}, 2)
	v.AddMetric("f1", "avg", []string{"t1"}, []string{"t1_val"}, 3)

	buks.StopAllBukScanner()
	time.Sleep(time.Millisecond * 10)
}

func TestAggBuckets2(t *testing.T) {
	ptsLi := map[point.Category]map[string][]*point.Point{}
	var fn UploadFunc = func(cat point.Category, n string, d any) error {
		if ptsLi[cat] == nil {
			ptsLi[cat] = map[string][]*point.Point{}
		}

		ptsLi[cat][n] = append(ptsLi[cat][n], d.([]*point.Point)...)
		return nil
	}

	buks := NewAggBkt(fn, nil)
	buks.CreateBucket(point.Metric, "bucket_a", time.Second*5, 0, false, nil)
	buks.CreateBucket(point.Metric, "bucket_a", 0, 2, false, nil)
	buks.CreateBucket(point.Metric, "bucket_a", 0, 2, false, nil)
	buks.CreateBucket(point.Metric, "bucket_b", 0, 2, false, nil)
	buks.CreateBucket(point.Logging, "bucket_b", 0, 2, false, nil)

	v, ok := buks.GetBucket(point.Metric, "bucket_a")
	assert.NotEqual(t, nil, v)
	assert.Equal(t, true, ok)

	v.AddMetric("f1", "avg", []string{"t1"}, []string{"t1_val"}, 1)
	v.AddMetric("f1", "avg", []string{"t1"}, []string{"t1_val"}, 2)
	v.AddMetric("f1", "avg", []string{"t1"}, []string{"t1_val"}, 3)

	if v, ok := buks.GetBucket(point.Metric, "bucket_b"); ok {
		assert.NotEqual(t, nil, v)

		v.AddMetric("f1", "avg", []string{"t1"}, []string{"t1_val"}, 1)
		v.AddMetric("f1", "avg", []string{"t1"}, []string{"t1_val"}, 2)
		v.AddMetric("f1", "avg", []string{"t1"}, []string{"t1_val"}, 3)
		v.stopScan()
	} else {
		assert.Equal(t, true, ok)
	}

	if v, ok := buks.GetBucket(point.Logging, "bucket_b"); ok {
		assert.NotEqual(t, nil, v)

		v.AddMetric("f1", "avg", []string{"t1"}, []string{"t1_val"}, 1)
		v.AddMetric("f1", "avg", []string{"t1"}, []string{"t1_val"}, 2)
		v.AddMetric("f1", "avg", []string{"t1"}, []string{"t1_val"}, 3)
		v.stopScan()
	} else {
		assert.Equal(t, true, ok)
	}

	buks.StopAllBukScanner()

	time.Sleep(time.Millisecond * 100)
}

func TestAggMetric(t *testing.T) {
	cases := []struct {
		action string
		d      []any
		o      any
		failed bool
	}{
		{
			action: "avg",
			d:      []any{1, 2, 1, 2},
			o:      1.5,
		},
		{
			action: "sum",
			d:      []any{1, 2, 1, 2},
			o:      6.0,
		},
		{
			action: "min",
			d:      []any{1, 2, 3, 5, 1, 2, 1},
			o:      1.0,
		},
		{
			action: "min",
			d:      []any{3, 1, 2},
			o:      1.0,
		},
		{
			action: "max",
			d:      []any{1, 2, 1, 2},
			o:      2.0,
		},
		{
			action: "max",
			d:      []any{-3, -1, -2},
			o:      -1.0,
		},
		{
			action: "set",
			d:      []any{1, 2, 1, 2, -1},
			o:      -1.0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.action, func(t *testing.T) {
			v, ok := NewAggMetric("", tc.action)
			assert.Equal(t, !tc.failed, ok)
			if v != nil {
				for _, d := range tc.d {
					v.Append(d)
				}
			}
			assert.Equal(t, tc.o, v.Value())
		})
	}
}

func TestAggBucketsUploadOutsideLockAndClonesTags(t *testing.T) {
	var (
		mu       sync.Mutex
		uploaded []*point.Point
		buks     *AggBuckets
	)

	fn := func(cat point.Category, n string, d any) error {
		// Re-entering AggBuckets/bucket inside UploadFunc must NOT deadlock.
		_, _ = buks.GetBucket(cat, n)
		mu.Lock()
		uploaded = append(uploaded, d.([]*point.Point)...)
		mu.Unlock()
		return nil
	}

	buks = NewAggBkt(fn, [][2]string{{"g", "gv"}})

	// 1. Count-only bucket (interval <= 0): flushes on count limit AND on StopAllBukScanner.
	constTags := map[string]string{"env": "prod"}
	buks.CreateBucket(point.Metric, "count_only", 0, 2, false, constTags)
	// Mutating caller's constTags after CreateBucket must not affect bucket tags.
	constTags["env"] = "mutated"

	buk, ok := buks.GetBucket(point.Metric, "count_only")
	require.True(t, ok)

	// Mismatched tagsName / tagsValue length is rejected cleanly.
	assert.False(t, buk.AddMetric("v", "sum", []string{"t1", "t2"}, []string{"only_one"}, 1))

	tagsVal := []string{"v1"}
	assert.True(t, buk.AddMetric("v", "sum", []string{"t1"}, tagsVal, 10))
	// Mutating caller's tagsVal slice after AddMetric must not affect aggregated point.
	tagsVal[0] = "mutated_val"

	// Second metric triggers count flush (10 + 20 = 30).
	assert.True(t, buk.AddMetric("v", "sum", []string{"t1"}, []string{"v1"}, 20))
	// Third metric stays buffered until StopAllBukScanner flushes count-only bucket.
	assert.True(t, buk.AddMetric("v", "sum", []string{"t1"}, []string{"v2"}, 5))

	buks.StopAllBukScanner()
	// Calling StopAllBukScanner again must not double-flush.
	buks.StopAllBukScanner()

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, uploaded, 2)

	byT1 := map[string]*point.Point{}
	for _, pt := range uploaded {
		byT1[pt.MapTags()["t1"]] = pt
	}
	require.Contains(t, byT1, "v1")
	require.Contains(t, byT1, "v2")
	assert.Equal(t, "prod", byT1["v1"].MapTags()["env"])
	assert.Equal(t, float64(30), byT1["v1"].InfluxFields()["v"])
	assert.Equal(t, "prod", byT1["v2"].MapTags()["env"])
	assert.Equal(t, float64(5), byT1["v2"].InfluxFields()["v"])
}

func TestAggBucketIntervalUploadOutsideLockNoDeadlock(t *testing.T) {
	done := make(chan struct{}, 1)
	var buks *AggBuckets

	fn := func(cat point.Category, n string, d any) error {
		if b, ok := buks.GetBucket(cat, n); ok {
			// Acquire bucket lock inside uploadFn; deadlocks if uploadFn was invoked while holding buk.Lock().
			b.AddMetric("f", "sum", []string{"k"}, []string{"v2"}, 1)
		}
		select {
		case done <- struct{}{}:
		default:
		}
		return nil
	}

	buks = NewAggBkt(fn, nil)
	buks.CreateBucket(point.Metric, "tick_bkt", 15*time.Millisecond, 0, false, nil)
	buk, ok := buks.GetBucket(point.Metric, "tick_bkt")
	require.True(t, ok)
	assert.True(t, buk.AddMetric("f", "sum", []string{"k"}, []string{"v1"}, 1))

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("interval upload deadlocked or did not fire")
	}

	buks.StopAllBukScanner()
}

func TestAggBucketsCreateBucketConcurrent(t *testing.T) {
	buks := NewAggBkt(nil, nil)
	defer buks.StopAllBukScanner()

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				buks.CreateBucket(point.Metric, "shared_bucket", 0, 100, false, map[string]string{"env": "prod"})
				buk, ok := buks.GetBucket(point.Metric, "shared_bucket")
				assert.True(t, ok)
				assert.NotNil(t, buk)
			}
		}()
	}
	wg.Wait()
}
