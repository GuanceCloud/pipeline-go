// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package funcs

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBoundedClockCacheEvictionAndConcurrency(t *testing.T) {
	c := newBoundedClockCache[int](4)
	for i := 0; i < 4; i++ {
		c.Put(fmt.Sprintf("k%d", i), i)
	}
	// Mark k0 and k1 hot; k2 and k3 remain cold after first sweep.
	_, ok := c.Get("k0")
	require.True(t, ok)
	_, ok = c.Get("k1")
	require.True(t, ok)

	// Inserting 2 more entries should evict cold entries without wiping the whole cache!
	c.Put("k4", 4)
	c.Put("k5", 5)

	kept := 0
	for i := 0; i < 6; i++ {
		if _, ok := c.Get(fmt.Sprintf("k%d", i)); ok {
			kept++
		}
	}
	assert.Equal(t, 4, kept, "clock cache must retain maxSize entries without whole-map flush")

	// Concurrent read/write race safety check.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				k := fmt.Sprintf("key-%d", (id*31+i)%12)
				if _, ok := c.Get(k); !ok {
					c.Put(k, i)
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestLoadJSONEscapedStringScratchAndDepthCacheBackfill(t *testing.T) {
	// 1. Exact depth tracking matches jsonMaxDepth across varied nesting shapes.
	docs := []string{
		`"hello\nworld"`,
		`{"a":"escaped \"quote\" \\ slash \u4e2d\u6587"}`,
		`{"a":[{"b":{"c":"line1\nline2\t\"end\""}}]}`,
		`[[[[1]]]]`,
	}
	var store vm.ObjectStore
	for _, doc := range docs {
		store.Reset()
		_, maxSeen, depthExceeded, ok := parseStrictJSONToVMWithDepth(&store, doc, maxJSONNestingDepth)
		require.False(t, depthExceeded)
		require.True(t, ok)
		wantDepth, wantOK := jsonMaxDepth(doc, maxJSONNestingDepth)
		require.True(t, wantOK)
		assert.Equal(t, wantDepth, maxSeen, "doc=%q", doc)
	}

	// 2. load_json backfills PointView CachedJSONDepth and IsValidJSONCached.
	reg := DefaultPipelineVMRegistry()
	prog, err := vm.CompileSource("load_json_cache.p", `v = load_json(_); add_key("ok", true)`, vm.CompileOptions{
		Profile:  vm.ProfilePipelineV1,
		Registry: reg,
	})
	require.NoError(t, err)
	schema := ptinput.NewFieldSchema("message", "ok")
	BindVMProgramSchema(prog, schema)

	doc := `{"nested":{"msg":"hello \"escaped\" world\nline2"}}`
	rawPt := point.NewPoint("eval", point.NewKVs(map[string]any{"message": doc}), point.WithTime(time.Now()))
	pv := ptinput.AcquirePointView()
	defer ptinput.ReleasePointView(pv)
	pv.Bind(rawPt, point.Logging, schema)

	v := vm.Acquire()
	defer vm.Release(v)
	require.NoError(t, v.Execute(prog, vm.ExecOptions{
		Input:     pv,
		SlotInput: pv.SlotInput(),
		HostPoint: pv,
	}))
	assert.True(t, pv.IsValidJSONCached(doc), "load_json should backfill IsValidJSONCached")
	d, okDepth, hit := pv.CachedJSONDepth(doc)
	assert.True(t, hit, "load_json should backfill CachedJSONDepth")
	assert.True(t, okDepth)
	assert.Equal(t, 2, d)
}

func TestAppendListCOWParityWithLegacy(t *testing.T) {
	script := `
a = [1, 2]
b = a
c = append(a, 3)
d = append(b, 4)
b[0] = 99
c[1] = 88

arr = []
for i = 0; i < 20; i = i + 1 {
	arr = append(arr, i)
}
add_key("a_out", a)
add_key("b_out", b)
add_key("c_out", c)
add_key("d_out", d)
add_key("arr_out", arr)
`
	legErr, vmErr, ptLeg, ptVM := runLegacyAndVM(t, script, map[string]any{"message": "ok"}, nil)
	require.NoError(t, legErr)
	require.NoError(t, vmErr)
	assert.Equal(t, ptLeg.Fields(), ptVM.Fields())
	assert.Equal(t, ptLeg.Tags(), ptVM.Tags())
}
