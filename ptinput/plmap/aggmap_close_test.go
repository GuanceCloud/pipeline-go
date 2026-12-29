package plmap

import (
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAggBucketsClosePreventsNewScanners(t *testing.T) {
	bkt := NewAggBkt(nil, nil)
	bkt.CreateBucket(point.Logging, "m1", 200*time.Millisecond, 0, false, nil)
	_, ok := bkt.GetBucket(point.Logging, "m1")
	require.True(t, ok)

	// StopAllBukScanner keeps backward compatibility: drains current buckets
	// without permanently closing the container.
	bkt.StopAllBukScanner()
	_, ok = bkt.GetBucket(point.Logging, "m1")
	assert.False(t, ok)

	bkt.CreateBucket(point.Logging, "m2", 200*time.Millisecond, 0, false, nil)
	_, ok = bkt.GetBucket(point.Logging, "m2")
	require.True(t, ok)

	// Close permanently retires the container so late agg_create calls cannot
	// spawn leaked scanner goroutines.
	bkt.Close()
	_, ok = bkt.GetBucket(point.Logging, "m2")
	assert.False(t, ok)

	bkt.CreateBucket(point.Logging, "m3", 200*time.Millisecond, 0, false, nil)
	_, ok = bkt.GetBucket(point.Logging, "m3")
	assert.False(t, ok, "CreateBucket after Close must not create a new bucket")
}
