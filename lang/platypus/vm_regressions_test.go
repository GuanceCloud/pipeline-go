package platypus_test

import (
	"maps"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/platypus/pkg/ast"
	plruntime "github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GuanceCloud/pipeline-go/lang"
	"github.com/GuanceCloud/pipeline-go/lang/platypus"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/pipeline-go/ptinput/funcs"
)

func TestNestedUseInCreatePointPreservesEffects(t *testing.T) {
	scriptsSrc := map[string]string{
		"main.p":  `create_point("outer", {}, use("inner.p"), category="L", after_use="mark.p"); drop()`,
		"inner.p": `create_point("inner", {}, {"message":"nested"}, category="L")`,
		"mark.p":  `add_key("marked", true)`,
	}

	for _, tc := range []struct {
		name    string
		backend lang.EngineBackend
	}{
		{name: "vm", backend: lang.BackendVM},
		{name: "legacy", backend: lang.BackendLegacy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scripts, errs := platypus.NewScripts(
				scriptsSrc,
				lang.WithCat(point.Logging),
				lang.WithBackend(tc.backend),
			)
			require.Empty(t, errs)
			for _, sc := range scripts {
				defer sc.Cleanup()
			}

			pt := point.NewPoint("source", point.NewKVs(map[string]any{"message": "original"}), point.WithTime(time.Now()))
			plpt := ptinput.PtWrap(point.Logging, pt)
			require.NoError(t, scripts["main.p"].Run(plpt, nil, nil))
			assert.True(t, plpt.Dropped())

			subs := plpt.GetSubPoint()
			require.Len(t, subs, 2)
			marks := map[string]any{}
			for _, sub := range subs {
				marks[sub.GetPtName()] = sub.Point().Get("marked")
			}
			assert.Equal(t, map[string]any{"outer": true, "inner": nil}, marks)
		})
	}
}

type oneShotAfterNCallsSignal struct {
	limit int32
	calls atomic.Int32
}

func (s *oneShotAfterNCallsSignal) ExitSignal() bool {
	return s.calls.Add(1) == s.limit
}

func TestAfterUseOneShotSignalInterruptsParentVM(t *testing.T) {
	scripts, errs := platypus.NewScripts(
		map[string]string{
			"main.p": `
create_point("sub", {}, {"k": "v"}, after_use="child.p")
add_key(after_ran, true)
`,
			"child.p": `
for i = 0; i < 1000; i += 1 {
	x = i
}
`,
		},
		lang.WithCat(point.Logging),
		lang.WithBackend(lang.BackendVM),
	)
	require.Empty(t, errs)
	for _, sc := range scripts {
		defer sc.Cleanup()
	}

	// Fires exactly once inside child.p, then returns false on subsequent parent checks.
	sig := &oneShotAfterNCallsSignal{limit: 4}
	pt := point.NewPoint("source", point.NewKVs(map[string]any{"message": "hello"}), point.WithTime(time.Now()))
	plpt := ptinput.PtWrap(point.Logging, pt)

	require.NoError(t, scripts["main.p"].Run(plpt, sig, nil))
	assert.Empty(t, plpt.GetSubPoint(), "subpoint must not be appended after signal interruption")
	assert.Nil(t, pt.Get("after_ran"), "parent VM must halt immediately when sub-VM exits by one-shot signal")
}

func TestNestedLegacyBuiltinInBridgedCallPreservesReturnValue(t *testing.T) {
	customCalls := maps.Clone(funcs.FuncsMap)
	customChecks := maps.Clone(funcs.FuncsCheckMap)
	customCalls["custom_tag_val"] = func(ctx *plruntime.Task, _ *ast.CallExpr) *errchain.PlError {
		ctx.Regs.ReturnAppend("from-legacy-tier2", ast.String)
		return nil
	}
	customChecks["custom_tag_val"] = func(_ *plruntime.Task, _ *ast.CallExpr) *errchain.PlError {
		return nil
	}

	scripts, errs := platypus.NewScripts(
		map[string]string{
			"main.p": `
cache_set("k", "from-cache", 60)
create_point("derived", {}, {"cached": cache_get("k"), "custom": custom_tag_val()}, category="L")
`,
		},
		lang.WithCat(point.Logging),
		lang.WithBackend(lang.BackendVM),
		lang.WithFn(customCalls, customChecks),
		lang.WithCache(),
	)
	require.Empty(t, errs)
	sc := scripts["main.p"]
	defer sc.Cleanup()

	pt := point.NewPoint("source", point.NewKVs(map[string]any{"message": "hello"}), point.WithTime(time.Now()))
	plpt := ptinput.PtWrap(point.Logging, pt)
	require.NoError(t, sc.Run(plpt, nil, nil))

	subs := plpt.GetSubPoint()
	require.Len(t, subs, 1)
	assert.Equal(t, "from-cache", subs[0].Point().Get("cached"))
	assert.Equal(t, "from-legacy-tier2", subs[0].Point().Get("custom"))
}

func TestCacheGetAppendLoopLinearMemory(t *testing.T) {
	scripts, errs := platypus.NewScripts(
		map[string]string{
			"main.p": `
cache_set("k", "val", 60)
out = []
for i = 0; i < 3000; i += 1 {
	v = cache_get("k")
	out = append(out, v)
}
add_key("cnt", len(out))
`,
		},
		lang.WithCat(point.Logging),
		lang.WithBackend(lang.BackendVM),
		lang.WithCache(),
	)
	require.Empty(t, errs)
	sc := scripts["main.p"]
	defer sc.Cleanup()

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	pt := point.NewPoint("source", point.NewKVs(map[string]any{"message": "hello"}), point.WithTime(time.Now()))
	plpt := ptinput.PtWrap(point.Logging, pt)
	require.NoError(t, sc.Run(plpt, nil, nil))
	assert.Equal(t, int64(3000), pt.Get("cnt"))

	runtime.ReadMemStats(&after)
	allocDelta := after.TotalAlloc - before.TotalAlloc
	assert.Less(t, allocDelta, uint64(32<<20), "native Tier-1 cache_get + append loop must stay linear in memory")
}

func TestRunBatchPointWindowRescuesContext(t *testing.T) {
	src := `
point_window(2, 2, ["host"])
drop()
if message == "err" {
	window_hit()
}
`
	for _, tc := range []struct {
		name    string
		backend lang.EngineBackend
	}{
		{name: "vm", backend: lang.BackendVM},
		{name: "legacy", backend: lang.BackendLegacy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scripts, errs := platypus.NewScripts(
				map[string]string{"win.p": src},
				lang.WithCat(point.Logging),
				lang.WithBackend(tc.backend),
				lang.WithPtWindow(),
			)
			require.Empty(t, errs)
			sc := scripts["win.p"]
			defer sc.Cleanup()

			msgs := []string{"m0", "m1", "m2", "err", "m4", "m5"}
			pts := make([]*point.Point, len(msgs))
			for i, m := range msgs {
				pts[i] = point.NewPoint("log",
					append(point.NewTags(map[string]string{"host": "h1"}), point.NewKVs(map[string]any{"message": m})...),
					point.WithTime(time.Now()),
				)
			}

			res := sc.RunBatch(pts, nil, nil)
			got := make([]string, 0, len(res.Kept))
			for _, pt := range res.Kept {
				got = append(got, pt.Get("message").(string))
			}
			// before=2 rescues m1,m2; after=2 emits err and m4 (total 2 hits consumed: err, m4).
			assert.Equal(t, []string{"m1", "m2", "err", "m4"}, got)
		})
	}
}
