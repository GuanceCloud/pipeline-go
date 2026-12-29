// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

package platypus_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GuanceCloud/pipeline-go/lang"
	"github.com/GuanceCloud/pipeline-go/lang/platypus"
	"github.com/GuanceCloud/pipeline-go/ptinput"
)

type latchAfterNCallsSignal struct {
	limit int32
	calls atomic.Int32
	fired atomic.Bool
}

func (s *latchAfterNCallsSignal) ExitSignal() bool {
	if s.fired.Load() {
		return true
	}
	if s.calls.Add(1) >= s.limit {
		s.fired.Store(true)
		return true
	}
	return false
}

func TestSinglePointSignalInterruptionSemantics(t *testing.T) {
	ts := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	t.Run("mid_script_signal_skips_status_mapping_drop_and_subpoints", func(t *testing.T) {
		scripts, errs := platypus.NewScripts(
			map[string]string{
				"interrupt.p": `
add_key(step1, "ok")
drop()
create_point("sub", {}, {"k": "v"})
for i = 0; i < 1000; i += 1 {
    x = i
}
add_key(step2, "done")
`,
			},
			lang.WithCat(point.Logging),
			lang.WithBackend(lang.BackendVM),
		)
		require.Empty(t, errs)
		sc := scripts["interrupt.p"]
		defer sc.Cleanup()

		// Fires after step1, drop, create_point, during the loop.
		// Entry=1, step1=2, drop=3, create_point=4 (and internal checks), loop=later.
		sig := &latchAfterNCallsSignal{limit: 6}
		pt := point.NewPoint("m", point.NewKVs(map[string]any{"message": "hello"}), point.WithTime(ts))
		plpt := ptinput.PtWrap(point.Logging, pt)

		err := sc.Run(plpt, sig, nil)
		require.NoError(t, err)
		assert.Equal(t, "ok", pt.Get("step1"), "prefix field mutation before signal should be preserved")
		assert.Nil(t, pt.Get("step2"), "code after signal must not run")
		assert.Nil(t, pt.Get("status"), "interrupted logging point must not receive default status mapping")
		assert.False(t, plpt.Dropped(), "interrupted point must not commit incomplete drop decision")
		assert.Empty(t, plpt.GetSubPoint(), "interrupted point must not publish partial subpoints")
	})

	t.Run("explicit_exit_still_applies_status_mapping_drop_and_subpoints", func(t *testing.T) {
		scripts, errs := platypus.NewScripts(
			map[string]string{
				"exit.p": `
add_key(step1, "ok")
create_point("sub", {}, {"k": "v"})
drop()
exit()
add_key(step2, "unreachable")
`,
			},
			lang.WithCat(point.Logging),
			lang.WithBackend(lang.BackendVM),
		)
		require.Empty(t, errs)
		sc := scripts["exit.p"]
		defer sc.Cleanup()

		pt := point.NewPoint("m", point.NewKVs(map[string]any{"message": "hello"}), point.WithTime(ts))
		plpt := ptinput.PtWrap(point.Logging, pt)

		err := sc.Run(plpt, vm.NewContextSignal(context.Background()), nil)
		require.NoError(t, err)
		assert.Equal(t, "ok", pt.Get("step1"))
		assert.Nil(t, pt.Get("step2"))
		assert.Equal(t, "info", pt.Get("status"), "normal script exit() must still apply logging status mapping")
		assert.True(t, plpt.Dropped(), "normal script exit() must preserve drop()")
		assert.Len(t, plpt.GetSubPoint(), 1, "normal script exit() must publish created subpoints")
	})

	t.Run("create_point_after_use_cancelled_does_not_append_subpoint", func(t *testing.T) {
		scripts, errs := platypus.NewScripts(
			map[string]string{
				"main.p": `
create_point("sub", {}, {"k": "v"}, after_use="child.p")
add_key(after, true)
`,
				"child.p": `
for i = 0; i < 1000; i += 1 {
    x = i
}
add_key(child_done, true)
`,
			},
			lang.WithCat(point.Logging),
			lang.WithBackend(lang.BackendVM),
		)
		require.Empty(t, errs)
		sc := scripts["main.p"]
		defer sc.Cleanup()
		defer scripts["child.p"].Cleanup()

		// Latch inside child.p after create_point starts running child.p.
		sig := &latchAfterNCallsSignal{limit: 4}
		pt := point.NewPoint("m", point.NewKVs(map[string]any{"message": "hello"}), point.WithTime(ts))
		plpt := ptinput.PtWrap(point.Logging, pt)

		require.NoError(t, sc.Run(plpt, sig, nil))
		assert.Empty(t, plpt.GetSubPoint(), "subpoint whose after_use was interrupted must not be published")
		assert.Nil(t, pt.Get("after"))
	})
}

func TestRunBatchStopOnSignalContract(t *testing.T) {
	ts := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	mkPt := func(msg string) *point.Point {
		return point.NewPoint("m", point.NewKVs(map[string]any{"message": msg}), point.WithTime(ts))
	}

	for _, backend := range []struct {
		name    string
		backend lang.EngineBackend
	}{
		{name: "vm", backend: lang.BackendVM},
		{name: "legacy", backend: lang.BackendLegacy},
		{name: "shadow_oracle", backend: lang.BackendShadowOracle},
	} {
		t.Run(backend.name+"/precancelled_with_leading_nil", func(t *testing.T) {
			scripts, errs := platypus.NewScripts(
				map[string]string{
					"b.p": `add_key(ran, true)`,
				},
				lang.WithCat(point.Logging),
				lang.WithBackend(backend.backend),
			)
			require.Empty(t, errs)
			sc := scripts["b.p"]
			defer sc.Cleanup()

			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			pts := []*point.Point{nil, mkPt("a"), mkPt("b")}
			res := sc.RunBatchWithEnv(pts, vm.NewContextSignal(ctx), nil, platypus.BatchEnv{StopOnSignal: true})

			assert.True(t, res.Interrupted)
			assert.Equal(t, 1, res.NextIndex, "NextIndex must point to original index of first unprocessed point")
			assert.Equal(t, 0, res.Processed)
			assert.Equal(t, 0, res.Errors)
			assert.Equal(t, 0, res.Dropped)
			assert.Empty(t, res.Kept)
			assert.Nil(t, pts[1].Get("ran"))
			assert.Nil(t, pts[1].Get("status"))
			assert.Nil(t, pts[2].Get("ran"))
			assert.Equal(t, uint64(0), sc.ShadowMismatches())
		})

		t.Run(backend.name+"/mid_batch_halt_stops_tail", func(t *testing.T) {
			scripts, errs := platypus.NewScripts(
				map[string]string{
					"mid.p": `
add_key(started, true)
if message == "cancel_me" {
    create_point("sub", {}, {"k": "v"})
    drop()
    for i = 0; i < 2000; i += 1 {
        x = i
    }
}
add_key(finished, true)
`,
				},
				lang.WithCat(point.Logging),
				lang.WithBackend(backend.backend),
			)
			require.Empty(t, errs)
			sc := scripts["mid.p"]
			defer sc.Cleanup()

			// Point 0 finishes cleanly (~4 signal checks); point 1 triggers mid-loop.
			sig := &latchAfterNCallsSignal{limit: 12}
			pts := []*point.Point{mkPt("ok0"), mkPt("cancel_me"), mkPt("tail2"), mkPt("tail3")}
			res := sc.RunBatchWithEnv(pts, sig, nil, platypus.BatchEnv{StopOnSignal: true})

			assert.True(t, res.Interrupted)
			assert.Equal(t, 2, res.Processed)
			assert.Equal(t, 2, res.NextIndex)
			assert.Equal(t, 0, res.Errors)
			assert.Equal(t, 0, res.Dropped)
			require.Len(t, res.Kept, 2)
			assert.Empty(t, res.SubPoints, "interrupted point must not publish partial subpoints")

			// Point 0 completed normally.
			assert.Equal(t, true, pts[0].Get("finished"))
			assert.Equal(t, "info", pts[0].Get("status"))

			// Point 1 started, stopped mid-script without status mapping.
			assert.Equal(t, true, pts[1].Get("started"))
			assert.Nil(t, pts[1].Get("finished"))
			assert.Nil(t, pts[1].Get("status"))

			// Tail points were never touched.
			assert.Nil(t, pts[2].Get("started"))
			assert.Nil(t, pts[2].Get("status"))
			assert.Nil(t, pts[3].Get("started"))
			assert.Nil(t, pts[3].Get("status"))

			assert.Equal(t, uint64(0), sc.ShadowMismatches())
		})
	}

	t.Run("empty_program_fast_path_honors_stop_on_signal", func(t *testing.T) {
		scripts, errs := platypus.NewScripts(
			map[string]string{"empty.p": `# comment only`},
			lang.WithCat(point.Logging),
			lang.WithBackend(lang.BackendVM),
		)
		require.Empty(t, errs)
		sc := scripts["empty.p"]
		defer sc.Cleanup()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		pts := []*point.Point{mkPt("a"), mkPt("b")}
		res := sc.RunBatchWithEnv(pts, vm.NewContextSignal(ctx), nil, platypus.BatchEnv{StopOnSignal: true})

		assert.True(t, res.Interrupted)
		assert.Equal(t, 0, res.Processed)
		assert.Equal(t, 0, res.NextIndex)
		assert.Empty(t, res.Kept)
		assert.Nil(t, pts[0].Get("status"))
		assert.Nil(t, pts[1].Get("status"))

		// Default StopOnSignal=false keeps backward-compatible Processed/Kept while still reporting Interrupted.
		pts2 := []*point.Point{mkPt("a"), mkPt("b")}
		resCompat := sc.RunBatch(pts2, vm.NewContextSignal(ctx), nil)
		assert.True(t, resCompat.Interrupted)
		assert.Equal(t, 2, resCompat.Processed)
		assert.Equal(t, 2, resCompat.NextIndex)
		assert.Len(t, resCompat.Kept, 2)
		assert.Nil(t, pts2[0].Get("status"))
	})
}

type benchTimeSinceSignal struct {
	started time.Time
	timeout time.Duration
}

func (s *benchTimeSinceSignal) ExitSignal() bool {
	return time.Since(s.started) >= s.timeout
}

func BenchmarkRunBatchSignalOverhead(b *testing.B) {
	scripts, errs := platypus.NewScripts(
		map[string]string{
			"bench.p": `
add_key(k1, "v1")
add_key(k2, "v2")
add_key(k3, "v3")
add_key(k4, "v4")
`,
		},
		lang.WithCat(point.Logging),
		lang.WithBackend(lang.BackendVM),
	)
	require.Empty(b, errs)
	sc := scripts["bench.p"]
	defer sc.Cleanup()

	ts := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	const batchSize = 64
	pts := make([]*point.Point, batchSize)
	for i := range pts {
		pts[i] = point.NewPoint("m", point.NewKVs(map[string]any{"message": "hello"}), point.WithTime(ts))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cases := []struct {
		name string
		sig  interface{ ExitSignal() bool }
	}{
		{name: "nil", sig: nil},
		{name: "ContextSignal", sig: vm.NewContextSignal(ctx)},
		{name: "timeSince", sig: &benchTimeSinceSignal{started: time.Now(), timeout: time.Hour}},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res := sc.RunBatchWithEnv(pts, tc.sig, nil, platypus.BatchEnv{StopOnSignal: true})
				if res.Processed != batchSize {
					b.Fatalf("expected %d processed, got %d", batchSize, res.Processed)
				}
			}
		})
	}
}
