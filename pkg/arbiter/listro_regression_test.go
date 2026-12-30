package arbiter_test

import (
	"runtime"
	"testing"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter"
	funcs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/trigger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArbiterInterleavedAppendAndDQLSeriesFirstLinearMemory(t *testing.T) {
	src := `
rows = []
first = nil
for i = 0; i < 4000; i += 1 {
	rows = append(rows, {"columns": {"v": i}})
	res = {"series": [rows]}
	first = dql_series_first(res, "v")
}
trigger(result=first, status="ok", related_data={"count": len(rows)})
`
	tr := trigger.NewTr()

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	err := arbiter.Run("main.p", src,
		arbiter.WithFuncs(funcs.Funcs),
		arbiter.WithTrigger(tr),
	)
	require.NoError(t, err)

	runtime.ReadMemStats(&after)
	allocDelta := after.TotalAlloc - before.TotalAlloc
	assert.Less(t, allocDelta, uint64(32<<20), "ListReadOnly in dql_series_first must not detach append() ownership into O(N^2) allocations")

	res := tr.Result()
	require.Len(t, res, 1)
	assert.Equal(t, int64(0), res[0].Result)
	assert.Equal(t, int64(4000), res[0].RelatedData["count"])
}
