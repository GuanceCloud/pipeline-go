package stats

import (
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockStats struct {
	mu    sync.Mutex
	calls int
}

func (m *mockStats) Metrics() []prometheus.Collector { return nil }
func (m *mockStats) WriteMetric(tags map[string]string, pt, ptDrop, ptError float64, cost time.Duration) {
	m.mu.Lock()
	m.calls++
	m.mu.Unlock()
}
func (m *mockStats) WriteEvent(event *ChangeEvent, tags map[string]string) {}
func (m *mockStats) ReadEvents(events []*ChangeEvent) []*ChangeEvent       { return nil }
func (m *mockStats) WriteUpdateTime(tags map[string]string)                {}

func TestBoundMetricRefreshesOnSetStats(t *testing.T) {
	defer SetStats(nil)

	tags := map[string]string{
		"category":  "logging",
		"name":      "nginx.p",
		"namespace": "default",
	}
	bm := NewBoundMetric(tags)

	// Nil stats is a safe no-op.
	SetStats(nil)
	bm.Write(1, 0, 0, time.Millisecond)

	// Bind to RecStats #1.
	st1 := NewRecStats("test", "pl", nil, 8)
	SetStats(st1)
	bm.Write(2, 1, 0, time.Millisecond)
	assert.Equal(t, float64(2), testutil.ToFloat64(st1.metric.plPtsVec.WithLabelValues("logging", "nginx.p", "default")))
	assert.Equal(t, float64(1), testutil.ToFloat64(st1.metric.plDropVec.WithLabelValues("logging", "nginx.p", "default")))

	// Swap to RecStats #2 — BoundMetric must refresh automatically.
	st2 := NewRecStats("test2", "pl", nil, 8)
	SetStats(st2)
	bm.Write(3, 0, 1, time.Millisecond)
	assert.Equal(t, float64(3), testutil.ToFloat64(st2.metric.plPtsVec.WithLabelValues("logging", "nginx.p", "default")))
	assert.Equal(t, float64(1), testutil.ToFloat64(st2.metric.plErrPtsVec.WithLabelValues("logging", "nginx.p", "default")))
	// st1 stays unchanged.
	assert.Equal(t, float64(2), testutil.ToFloat64(st1.metric.plPtsVec.WithLabelValues("logging", "nginx.p", "default")))

	// Swap to custom non-MetricBinder implementation.
	ms := &mockStats{}
	SetStats(ms)
	bm.Write(1, 0, 0, time.Millisecond)
	require.Equal(t, 1, ms.calls)
}

func BenchmarkWriteMetricLegacy(b *testing.B) {
	st := NewRecStats("bench", "legacy", nil, 8)
	SetStats(st)
	defer SetStats(nil)

	tags := map[string]string{
		"category":  "logging",
		"name":      "nginx.p",
		"namespace": "default",
	}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			WriteMetric(tags, 1, 0, 0, time.Microsecond)
		}
	})
}

func BenchmarkWriteMetricBound(b *testing.B) {
	st := NewRecStats("bench", "bound", nil, 8)
	SetStats(st)
	defer SetStats(nil)

	tags := map[string]string{
		"category":  "logging",
		"name":      "nginx.p",
		"namespace": "default",
	}
	bm := NewBoundMetric(tags)
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			bm.Write(1, 0, 0, time.Microsecond)
		}
	})
}
