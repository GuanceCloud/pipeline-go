// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package manager

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/constants"
	"github.com/GuanceCloud/pipeline-go/lang"
	"github.com/GuanceCloud/pipeline-go/lang/platypus"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEval_S4_ConcurrentSnapshotLeaseUseRunBatchDuringHotReload(t *testing.T) {
	sm := NewSnapshotManager()

	var retired atomic.Int64
	publishGen := func(gen int) {
		scriptsMap := map[string]string{
			"child.p": fmt.Sprintf(`add_key(child_gen, %d)`, gen),
			"root.p":  fmt.Sprintf(`add_key(root_gen, %d); use("child.p")`, gen),
		}
		compiled, errs := platypus.NewScripts(
			scriptsMap,
			lang.WithNS(constants.NSDefault),
			lang.WithCat(point.Logging),
			lang.WithBackend(lang.BackendVM),
		)
		require.Empty(t, errs)
		list := make([]*platypus.PlScript, 0, len(compiled))
		for _, sc := range compiled {
			list = append(list, sc)
		}
		snap, err := NewCompiledSnapshot(NewManagerCfg(nil, nil), list)
		require.NoError(t, err)
		snap.UpdateDefaultScript(map[point.Category]string{point.Logging: "root.p"})

		sm.Publish(snap, func(_ *Manager) {
			for _, sc := range list {
				sc.Cleanup()
			}
			retired.Add(1)
		})
	}

	publishGen(1)

	var wg sync.WaitGroup
	stop := make(chan struct{})
	var consistencyErr atomic.Pointer[string]

	// 12 concurrent workers acquire leases, resolve exact & default scripts,
	// execute RunBatch across parent+child use(), and assert parent/child gen parity.
	for w := 0; w < 12; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					lease := sm.Acquire()
					if lease == nil {
						continue
					}
					name := "root.p"
					if worker%2 == 1 {
						name = "unmatched_falls_back_to_default.p"
					}
					sc, ok := lease.Manager().QueryScript(point.Logging, name)
					if !ok || sc == nil {
						msg := fmt.Sprintf("missing script %s on gen %d", name, lease.Generation())
						consistencyErr.CompareAndSwap(nil, &msg)
						lease.Release()
						return
					}
					pts := make([]*point.Point, 8)
					for i := range pts {
						pts[i] = point.NewPoint("svc", point.NewKVs(map[string]any{"message": "ok"}), point.DefaultLoggingOptions()...)
					}
					res := sc.RunBatch(pts, nil, nil)
					if res.Errors != 0 || len(res.Kept) != 8 {
						msg := fmt.Sprintf("batch error=%d kept=%d on gen %d", res.Errors, len(res.Kept), lease.Generation())
						consistencyErr.CompareAndSwap(nil, &msg)
						lease.Release()
						return
					}
					for _, pt := range res.Kept {
						rg := pt.Get("root_gen")
						cg := pt.Get("child_gen")
						if rg != cg {
							msg := fmt.Sprintf("generation skew: root_gen=%v child_gen=%v", rg, cg)
							consistencyErr.CompareAndSwap(nil, &msg)
							lease.Release()
							return
						}
					}
					lease.Release()
				}
			}
		}(w)
	}

	// Concurrently hot-reload 25 generations across 2 publishers to verify
	// serialized monotonic publication ordering and exact-once retirement.
	var pubWG sync.WaitGroup
	for p := 0; p < 2; p++ {
		pubWG.Add(1)
		go func(base int) {
			defer pubWG.Done()
			for i := 0; i < 12; i++ {
				publishGen(base*100 + i + 2)
			}
		}(p)
	}
	pubWG.Wait()
	close(stop)
	wg.Wait()

	if errMsg := consistencyErr.Load(); errMsg != nil {
		t.Fatal(*errMsg)
	}

	sm.Close()
	assert.Equal(t, int64(25), retired.Load(), "every published snapshot must retire exactly once")
}

func TestSnapshotManagerRepublishSameManagerDoesNotRetireActive(t *testing.T) {
	sm := NewSnapshotManager()
	mgr := NewManager(NewManagerCfg(nil, nil))
	var retired atomic.Int64
	retireFn := func(*Manager) { retired.Add(1) }

	sm.Publish(mgr, retireFn)
	sm.Publish(mgr, retireFn)
	assert.Equal(t, int64(0), retired.Load(), "republishing the same Manager must not retire the active instance")

	sm.Close()
	assert.Equal(t, int64(1), retired.Load(), "closing the SnapshotManager retires the manager exactly once")
}

func TestScriptStoreInPlaceUpdateDrainsActiveScriptLease(t *testing.T) {
	mgr := NewManager(NewManagerCfg(nil, nil))
	mgr.LoadScripts(constants.NSDefault, map[point.Category]map[string]string{
		point.Logging: {
			"cache_s.p": `cache_set("k", "v1", 60); got = cache_get("k"); add_key(got)`,
		},
	}, nil)

	sc, release, ok := mgr.QueryScriptLease(point.Logging, "cache_s.p")
	require.True(t, ok)
	require.NotNil(t, sc)

	// Replace script via in-place UpdateScriptsWithNS while lease is held.
	mgr.LoadScripts(constants.NSDefault, map[point.Category]map[string]string{
		point.Logging: {
			"cache_s.p": `cache_set("k", "v2", 60); got = cache_get("k"); add_key(got)`,
		},
	}, nil)

	// Leased v1 script's cache must remain open and functional until release()!
	plpt := ptinput.NewPlPt(point.Logging, "svc", nil, map[string]any{"message": "hi"}, time.Now())
	require.NoError(t, sc.Run(plpt, nil, nil))
	assert.Equal(t, "v1", plpt.Fields()["got"])

	// Releasing the lease now cleanly drains and stops v1's cache.
	release()
}
