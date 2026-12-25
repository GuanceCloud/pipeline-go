package ptinput

import (
	"sync"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPtCompositeConcurrentNoDataRace(t *testing.T) {
	require.False(t, point.EnableDictField)

	sampleMap := map[string]any{
		"s": "hello",
		"i": int64(42),
		"f": 3.14,
		"b": true,
	}

	var wg sync.WaitGroup
	// Concurrent readers calling cliutils point.Field.Raw() (reads point.EnableDictField without lock).
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pt := point.NewPoint("race_raw", point.NewKVs(map[string]any{"k": "v"}))
			for i := 0; i < 500; i++ {
				for _, kv := range pt.KVs() {
					_ = kv.Raw()
				}
				assert.False(t, point.EnableDictField)
			}
		}()
	}

	// Concurrent pipeline workers setting and reading composite map/list fields.
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				plpt := NewPlPt(point.Logging, "race_pl", nil, map[string]any{"msg": "ok"}, time.Now())
				require.True(t, plpt.Set("meta", sampleMap, ast.Map))
				v, dt, err := plpt.GetRaw("meta")
				require.NoError(t, err)
				require.Equal(t, ast.Map, dt)
				m, ok := v.(map[string]any)
				require.True(t, ok)
				assert.Equal(t, "hello", m["s"])
				assert.Equal(t, int64(42), m["i"])
				assert.Equal(t, 3.14, m["f"])
				assert.Equal(t, true, m["b"])

				require.True(t, plpt.Set("arr", []any{int64(1), int64(2), int64(3)}, ast.List))
				av, adt, err := plpt.GetRaw("arr")
				require.NoError(t, err)
				require.Equal(t, ast.List, adt)
				assert.Equal(t, []any{int64(1), int64(2), int64(3)}, av)
			}
		}()
	}
	wg.Wait()
	require.False(t, point.EnableDictField)
}

func BenchmarkPtCompositeParallel(b *testing.B) {
	sampleMap := map[string]any{
		"env":     "prod",
		"code":    int64(200),
		"latency": 12.5,
		"ok":      true,
	}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		pt := NewPlPt(point.Logging, "bench", nil, map[string]any{"message": "x"}, time.Now())
		for pb.Next() {
			pt.Set("meta", sampleMap, ast.Map)
			_, _, _ = pt.GetRaw("meta")
		}
	})
}
