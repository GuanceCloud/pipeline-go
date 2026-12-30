package plmap

import (
	"fmt"
	"sync"
	"testing"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/stretchr/testify/assert"
)

func TestAggBucketsCreateBucketExtraTagsVisibleBeforePublish(t *testing.T) {
	var mu sync.Mutex
	var missingExtra int

	buks := NewAggBkt(func(_ point.Category, _ string, elem any) error {
		pts, _ := elem.([]*point.Point)
		mu.Lock()
		defer mu.Unlock()
		for _, pt := range pts {
			if pt.Get("env") != "prod" {
				missingExtra++
			}
		}
		return nil
	}, nil)
	defer buks.Close()

	for round := 0; round < 50; round++ {
		name := fmt.Sprintf("bkt_%d", round)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			buks.CreateBucket(point.Metric, name, 0, 1, false, map[string]string{"env": "prod"})
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				if buk, ok := buks.GetBucket(point.Metric, name); ok {
					buk.AddMetric("v", "sum", []string{"host"}, []string{"h1"}, 1)
					return
				}
			}
		}()
		wg.Wait()
	}

	mu.Lock()
	assert.Equal(t, 0, missingExtra, "extraTags must be initialized before bucket is published to concurrent readers")
	mu.Unlock()
}
