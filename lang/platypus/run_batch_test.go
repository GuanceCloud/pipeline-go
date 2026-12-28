// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package platypus_test

import (
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/constants"
	"github.com/GuanceCloud/pipeline-go/lang"
	"github.com/GuanceCloud/pipeline-go/lang/platypus"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/pipeline-go/ptinput/funcs"
	"github.com/GuanceCloud/platypus/pkg/ast"
	plruntime "github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fixedSignal struct {
	triggered bool
}

func (s *fixedSignal) ExitSignal() bool {
	return s.triggered
}

type pointSnapshot struct {
	name      string
	timeNano  int64
	tags      map[string]string
	fields    map[string]any
	fieldKind map[string]string
	dropped   bool
	hadErr    bool
	subCount  int
	subNames  []string
	subFields []map[string]any
}

func snapshotPoint(pt *point.Point, dropped, hadErr bool, subs []ptinput.PlInputPt) pointSnapshot {
	wrap := ptinput.PtWrap(point.Logging, pt)
	fk := make(map[string]string, len(pt.KVs()))
	for _, kv := range pt.KVs() {
		fk[kv.Key] = fmt.Sprintf("%T:%v", kv.Val, kv.IsTag)
	}
	subNames := make([]string, len(subs))
	subFields := make([]map[string]any, len(subs))
	for i, s := range subs {
		subNames[i] = s.GetPtName()
		subFields[i] = s.Fields()
	}
	return pointSnapshot{
		name:      pt.Name(),
		timeNano:  pt.Time().UnixNano(),
		tags:      wrap.Tags(),
		fields:    wrap.Fields(),
		fieldKind: fk,
		dropped:   dropped,
		hadErr:    hadErr,
		subCount:  len(subs),
		subNames:  subNames,
		subFields: subFields,
	}
}

func cloneTestPoints(src []*point.Point) []*point.Point {
	out := make([]*point.Point, len(src))
	for i, pt := range src {
		if pt == nil {
			continue
		}
		kvs := pt.KVs()
		cpKVs := make(point.KVs, 0, len(kvs))
		for _, kv := range kvs {
			if kv == nil {
				continue
			}
			cp := *kv
			switch v := kv.Val.(type) {
			case *point.Field_S:
				sv := *v
				cp.Val = &sv
			case *point.Field_I:
				iv := *v
				cp.Val = &iv
			case *point.Field_U:
				uv := *v
				cp.Val = &uv
			case *point.Field_F:
				fv := *v
				cp.Val = &fv
			case *point.Field_B:
				bv := *v
				cp.Val = &bv
			case *point.Field_D:
				b := make([]byte, len(v.D))
				copy(b, v.D)
				cp.Val = &point.Field_D{D: b}
			case *point.Field_A:
				if v.A != nil {
					av := *v.A
					b := make([]byte, len(v.A.Value))
					copy(b, v.A.Value)
					av.Value = b
					cp.Val = &point.Field_A{A: &av}
				}
			}
			cpKVs = append(cpKVs, &cp)
		}
		var opts []point.Option
		if !pt.Time().IsZero() {
			opts = append(opts, point.WithTime(pt.Time()))
		}
		out[i] = point.NewPoint(pt.Name(), cpKVs, opts...)
	}
	return out
}

func runSingleAll(t *testing.T, sc *platypus.PlScript, cat point.Category, pts []*point.Point, opt *lang.LogOption) ([]pointSnapshot, int, int, int, int) {
	t.Helper()
	snaps := make([]pointSnapshot, len(pts))
	var processed, dropped, errs, totalSubs int
	for i, pt := range pts {
		if pt == nil {
			continue
		}
		processed++
		plpt := ptinput.PtWrap(cat, pt)
		err := sc.Run(plpt, nil, opt)
		hadErr := err != nil
		if hadErr {
			errs++
			for _, sub := range plpt.GetSubPoint() {
				sub.KeyTime2Time()
			}
		} else if plpt.Dropped() {
			dropped++
		}
		subs := plpt.GetSubPoint()
		totalSubs += len(subs)
		snaps[i] = snapshotPoint(pt, !hadErr && plpt.Dropped(), hadErr, subs)
	}
	return snaps, processed, dropped, errs, totalSubs
}

func assertBatchMatchesSingle(
	t *testing.T,
	scripts map[string]string,
	entry string,
	cat point.Category,
	templatePts []*point.Point,
	opt *lang.LogOption,
	extraOpts ...lang.Option,
) {
	t.Helper()

	legOpts := append([]lang.Option{lang.WithCat(cat), lang.WithCache(), lang.WithBackend(lang.BackendLegacy)}, extraOpts...)
	vmOpts := append([]lang.Option{lang.WithCat(cat), lang.WithCache(), lang.WithBackend(lang.BackendVM)}, extraOpts...)

	legMap, legErrs := platypus.NewScripts(scripts, legOpts...)
	require.Empty(t, legErrs)
	defer func() {
		for _, s := range legMap {
			s.Cleanup()
		}
	}()

	vmMap, vmErrs := platypus.NewScripts(scripts, vmOpts...)
	require.Empty(t, vmErrs)
	defer func() {
		for _, s := range vmMap {
			s.Cleanup()
		}
	}()

	legSinglePts := cloneTestPoints(templatePts)
	vmSinglePts := cloneTestPoints(templatePts)
	legBatchPts := cloneTestPoints(templatePts)
	vmBatchPts := cloneTestPoints(templatePts)

	legSnaps, legProc, legDrop, legErrCnt, legSubs := runSingleAll(t, legMap[entry], cat, legSinglePts, opt)
	vmSnaps, vmProc, vmDrop, vmErrCnt, vmSubs := runSingleAll(t, vmMap[entry], cat, vmSinglePts, opt)

	require.Equal(t, legProc, vmProc)
	require.Equal(t, legDrop, vmDrop)
	require.Equal(t, legErrCnt, vmErrCnt)
	require.Equal(t, legSubs, vmSubs)
	for i := range templatePts {
		if templatePts[i] == nil {
			continue
		}
		assert.Equal(t, legSnaps[i], vmSnaps[i], "Legacy Run vs VM Run mismatch at point %d", i)
	}

	legBatchRes := legMap[entry].RunBatch(legBatchPts, nil, opt)
	vmBatchRes := vmMap[entry].RunBatch(vmBatchPts, nil, opt)

	assert.Equal(t, legProc, legBatchRes.Processed, "Legacy RunBatch Processed")
	assert.Equal(t, legDrop, legBatchRes.Dropped, "Legacy RunBatch Dropped")
	assert.Equal(t, legErrCnt, legBatchRes.Errors, "Legacy RunBatch Errors")
	assert.Equal(t, legSubs, len(legBatchRes.SubPoints), "Legacy RunBatch SubPoints")

	assert.Equal(t, legProc, vmBatchRes.Processed, "VM RunBatch Processed")
	assert.Equal(t, legDrop, vmBatchRes.Dropped, "VM RunBatch Dropped")
	assert.Equal(t, legErrCnt, vmBatchRes.Errors, "VM RunBatch Errors")
	assert.Equal(t, legSubs, len(vmBatchRes.SubPoints), "VM RunBatch SubPoints")
	assert.Equal(t, len(legBatchRes.Kept), len(vmBatchRes.Kept), "VM RunBatch Kept count")

	// Verify exact per-point mutations (including physical Field_A/Field_D/Field_U types and tags).
	for i := range templatePts {
		if templatePts[i] == nil {
			continue
		}
		legBWrap := ptinput.PtWrap(cat, legBatchPts[i])
		vmBWrap := ptinput.PtWrap(cat, vmBatchPts[i])

		assert.Equal(t, legSnaps[i].name, vmBatchPts[i].Name(), "point %d measurement", i)
		assert.Equal(t, legSnaps[i].timeNano, vmBatchPts[i].Time().UnixNano(), "point %d time", i)
		assert.Equal(t, legSnaps[i].tags, vmBWrap.Tags(), "point %d tags", i)
		assert.Equal(t, legSnaps[i].fields, vmBWrap.Fields(), "point %d fields", i)
		assert.Equal(t, legBWrap.Tags(), vmBWrap.Tags(), "point %d tags vs legacy batch", i)
		assert.Equal(t, legBWrap.Fields(), vmBWrap.Fields(), "point %d fields vs legacy batch", i)

		gotFK := make(map[string]string, len(vmBatchPts[i].KVs()))
		for _, kv := range vmBatchPts[i].KVs() {
			gotFK[kv.Key] = fmt.Sprintf("%T:%v", kv.Val, kv.IsTag)
		}
		assert.Equal(t, legSnaps[i].fieldKind, gotFK, "point %d physical field kinds/tag flags", i)
	}

	// Verify sub-point parity across Legacy RunBatch vs VM RunBatch.
	require.Equal(t, len(legBatchRes.SubPlPts), len(vmBatchRes.SubPlPts))
	for i := range legBatchRes.SubPlPts {
		assert.Equal(t, legBatchRes.SubPlPts[i].GetPtName(), vmBatchRes.SubPlPts[i].GetPtName(), "sub[%d] name", i)
		assert.Equal(t, legBatchRes.SubPlPts[i].PtTime().UnixNano(), vmBatchRes.SubPlPts[i].PtTime().UnixNano(), "sub[%d] time", i)
		assert.Equal(t, legBatchRes.SubPlPts[i].Tags(), vmBatchRes.SubPlPts[i].Tags(), "sub[%d] tags", i)
		assert.Equal(t, legBatchRes.SubPlPts[i].Fields(), vmBatchRes.SubPlPts[i].Fields(), "sub[%d] fields", i)
	}
}

func TestRunBatchDifferentialOracle_IsolationAndSemantics(t *testing.T) {
	ts := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	t.Run("locals_containers_exit_drop_use_errors_subpoints_and_nils", func(t *testing.T) {
		scripts := map[string]string{
			"child.p": `
child_local = "from_child_" + mode
add_key(child_ran, child_local)
if mode == "child_exit" {
    add_key(child_exited, true)
    exit()
    add_key(child_unreachable, true)
}
if mode == "child_err" {
    add_key(child_prefix, "yes")
    create_point("child_sub", {"src": "child"}, {"v": 7})
    xs = [1]
    bad = xs[99]
}
add_key(child_finished, true)
`,
			"main.p": `
add_key(seen_mode, mode)
if mode == "locals_and_containers" {
    secret_local = "leaked_value"
    m = {"k": 123, "nested": [1, 2, 3]}
    l = [10, 20, 30]
    acc = 0
    for x in l {
        acc += x
    }
    m["sum"] = acc
    add_key(local_sum, m["sum"])
    setopt(status_mapping=false)
    add_key(status, "e")
    create_point("sub_a", {"m": mode}, {"cnt": acc})
} elif mode == "check_no_leak" {
    # If secret_local or m or l leaked from point 0, these would be non-nil!
    add_key(has_secret, secret_local != nil)
    add_key(has_m, m != nil)
    add_key(has_l, l != nil)
    add_key(status, "e")
} elif mode == "drop_me" {
    add_key(before_drop, "kept_on_pt")
    create_point("sub_dropped", {"m": mode}, {"n": 1})
    drop()
} elif mode == "main_exit" {
    add_key(before_exit, "yes")
    exit()
    add_key(after_exit, "no")
} elif mode == "main_err" {
    add_key(before_err, "committed")
    set_tag(err_tag, "t_err")
    create_point("sub_before_err", {"m": mode}, {"n": 2})
    a = [1]
    boom = a[42]
    add_key(after_err, "never")
} elif mode == "child_exit" || mode == "child_err" || mode == "child_ok" {
    use("child.p")
    add_key(parent_after_child, true)
}
add_key(tail_reached, true)
`,
		}

		mk := func(mode string) *point.Point {
			return point.NewPoint("app", point.NewKVs(map[string]any{
				"message": "msg-" + mode,
				"mode":    mode,
			}), point.WithTime(ts))
		}

		pts := []*point.Point{
			nil,
			mk("locals_and_containers"),
			mk("check_no_leak"),
			mk("drop_me"),
			mk("main_exit"),
			nil,
			mk("main_err"),
			mk("check_no_leak"),
			mk("child_exit"),
			mk("child_err"),
			mk("child_ok"),
			nil,
		}

		assertBatchMatchesSingle(t, scripts, "main.p", point.Logging, pts, nil)
	})

	t.Run("mixed_schema_and_physical_Field_A_D_U_parity", func(t *testing.T) {
		arr, err := point.NewAnyArray("x", "y")
		require.NoError(t, err)
		dict, err := point.NewAny(&point.Map{
			Map: map[string]*point.BasicTypes{
				"k": {X: &point.BasicTypes_S{S: "v"}},
			},
		})
		require.NoError(t, err)

		scripts := map[string]string{
			"mixed.p": `
if a != nil {
    add_key(saw_a, a)
}
if mode == "rename_phys" {
    rename(arr_out, arr_in)
    rename(bin_out, bin_in)
    rename(u64_out, u64_in)
    rename(dict_out, dict_in)
} elif mode == "recreate_tag_as_field" {
    drop_key(a)
    add_key(a, "now_field")
} elif mode == "mutate_raw_container" {
    raw_d = pt_kvs_get("dict_in", raw=true)
    if raw_d != nil {
        add_key(dict_k, raw_d["k"])
    }
    pt_kvs_set("new_map", {"x": 1}, raw=true)
} else {
    set_tag(a, "tag_from_script")
}
`,
		}

		pt0 := point.NewPoint("m", func() point.KVs {
			kvs := point.NewKVs(map[string]any{"mode": "tag_exists", "message": "0"})
			return kvs.SetTag("a", "orig_tag")
		}(), point.WithTime(ts))

		pt1 := point.NewPoint("m", point.NewKVs(map[string]any{
			"mode":    "field_exists",
			"a":       "orig_field",
			"message": "1",
		}), point.WithTime(ts))

		pt2 := point.NewPoint("m", point.NewKVs(map[string]any{
			"mode":    "missing_a",
			"message": "2",
		}), point.WithTime(ts))

		pt3 := point.NewPoint("m", point.KVs{
			point.NewKV("mode", "rename_phys"),
			point.NewKV("arr_in", arr),
			point.NewKV("bin_in", []byte{0xff, 0x00, 0x7f}),
			point.NewKV("u64_in", uint64(math.MaxUint64)),
			point.NewKV("dict_in", dict),
		}, point.WithTime(ts))

		pt4 := point.NewPoint("m", func() point.KVs {
			kvs := point.NewKVs(map[string]any{"mode": "recreate_tag_as_field"})
			return kvs.SetTag("a", "old_tag")
		}(), point.WithTime(ts))

		pt5 := point.NewPoint("m", point.KVs{
			point.NewKV("mode", "mutate_raw_container"),
			point.NewKV("dict_in", dict),
		}, point.WithTime(ts))

		pts := []*point.Point{pt0, pt1, pt2, pt3, pt4, pt5}
		assertBatchMatchesSingle(t, scripts, "mixed.p", point.Logging, pts, nil)
	})

	t.Run("log_options_disable_and_ignore_status", func(t *testing.T) {
		scripts := map[string]string{
			"opt.p": `
if code >= 500 {
    add_key(status, "ERROR")
} elif code == 200 {
    add_key(status, "OK")
} else {
    add_key(status, "debug")
}
`,
		}
		mk := func(code int64) *point.Point {
			return point.NewPoint("svc", point.NewKVs(map[string]any{
				"message": "req",
				"code":    code,
			}), point.WithTime(ts))
		}
		pts := []*point.Point{mk(500), mk(200), mk(100), mk(200)}

		assertBatchMatchesSingle(t, scripts, "opt.p", point.Logging, pts, &lang.LogOption{
			DisableAddStatusField: true,
			IgnoreStatus:          []string{"debug"},
		})
		assertBatchMatchesSingle(t, scripts, "opt.p", point.Logging, pts, &lang.LogOption{
			DisableAddStatusField: false,
			IgnoreStatus:          []string{"ok", "DEBUG"},
		})
	})

	t.Run("empty_script_and_edge_batch_shapes", func(t *testing.T) {
		scripts := map[string]string{"empty.p": "# only a comment\n"}
		mk := func(msg string) *point.Point {
			return point.NewPoint("svc", point.NewKVs(map[string]any{
				"message": msg,
				"time":    ts.Add(time.Second).UnixNano(),
			}), point.WithTime(ts))
		}

		assertBatchMatchesSingle(t, scripts, "empty.p", point.Logging, []*point.Point{mk("a"), nil, mk("b")}, nil)
		assertBatchMatchesSingle(t, scripts, "empty.p", point.Logging, []*point.Point{mk("only")}, nil)

		vmMap, errs := platypus.NewScripts(scripts, lang.WithCat(point.Logging), lang.WithBackend(lang.BackendVM))
		require.Empty(t, errs)
		sc := vmMap["empty.p"]
		defer sc.Cleanup()

		resEmpty := sc.RunBatch(nil, nil, nil)
		assert.Equal(t, 0, resEmpty.Processed)
		assert.Equal(t, 0, resEmpty.Errors)
		assert.Empty(t, resEmpty.Kept)

		resAllNil := sc.RunBatch([]*point.Point{nil, nil}, nil, nil)
		assert.Equal(t, 0, resAllNil.Processed)
		assert.Equal(t, 0, resAllNil.Errors)
		assert.Empty(t, resAllNil.Kept)
	})

	t.Run("rename_followed_by_rewrite_and_chained_rename_no_aliasing", func(t *testing.T) {
		arr, err := point.NewAnyArray("x", "y")
		require.NoError(t, err)

		// 1) Logging 1-line rename(raw_status, status): ProcLoggingStatus must not
		// overwrite raw_status when writing normalized status back into the source slot.
		assertBatchMatchesSingle(
			t,
			map[string]string{"ren_status.p": `rename(raw_status, status)`},
			"ren_status.p",
			point.Logging,
			[]*point.Point{
				point.NewPoint("log", point.NewKVs(map[string]any{"status": "ERR", "message": "m1"}), point.WithTime(ts)),
				point.NewPoint("log", point.NewKVs(map[string]any{"status": "OK", "message": "m2"}), point.WithTime(ts)),
				point.NewPoint("log", point.NewKVs(map[string]any{"message": "m3"}).SetTag("status", "WARN"), point.WithTime(ts)),
			},
			nil,
		)

		// 2) Rename + immediate rewrite across str/int/float/bool/tag, chained renames,
		// physical Field_A/Field_D/Field_U, and across use("child.p").
		scripts := map[string]string{
			"child_ren.p": `
rename(child_dst, child_src)
add_key(child_src, "NEW_CHILD_SRC")
`,
			"ren.p": `
rename(dst_s, src_s)
add_key(src_s, "NEW_S")

rename(dst_i, src_i)
add_key(src_i, 999)

rename(dst_f, src_f)
add_key(src_f, 9.5)

rename(dst_b, src_b)
add_key(src_b, false)

rename(dst_t, src_t)
set_tag(src_t, "NEW_TAG")

rename(mid_c, chain_a)
rename(end_c, mid_c)
add_key(chain_a, "CLOBBER_A")
add_key(mid_c, "CLOBBER_MID")

rename(arr_out, arr_in)
add_key(arr_in, "NEW_ARR_STR")

rename(bin_out, bin_in)
add_key(bin_in, "NEW_BIN_STR")

rename(u64_out, u64_in)
add_key(u64_in, 123)

use("child_ren.p")
`,
		}

		mk := func(suffix string) *point.Point {
			kvs := point.KVs{
				point.NewKV("src_s", "ORIG_S_"+suffix),
				point.NewKV("src_i", int64(42)),
				point.NewKV("src_f", float64(3.25)),
				point.NewKV("src_b", true),
				point.NewKV("chain_a", "ORIG_CHAIN_"+suffix),
				point.NewKV("mid_c", "PREEXISTING_MID_"+suffix),
				point.NewKV("arr_in", arr),
				point.NewKV("bin_in", []byte{0xde, 0xad, 0xbe, 0xef}),
				point.NewKV("u64_in", uint64(math.MaxUint64)),
				point.NewKV("child_src", "ORIG_CHILD_"+suffix),
			}
			kvs = kvs.SetTag("src_t", "ORIG_TAG_"+suffix)
			return point.NewPoint("app", kvs, point.WithTime(ts))
		}

		assertBatchMatchesSingle(t, scripts, "ren.p", point.Logging, []*point.Point{mk("1"), mk("2")}, nil)
	})

	t.Run("all_errors_and_error_positions", func(t *testing.T) {
		scripts := map[string]string{
			"errpos.p": `
add_key(step, "before")
if fail == true {
    a = [1]
    x = a[5]
}
add_key(done, true)
`,
		}
		mk := func(fail bool) *point.Point {
			return point.NewPoint("m", point.NewKVs(map[string]any{"fail": fail}), point.WithTime(ts))
		}
		// Error at index 0, consecutive errors, error at last index, single error point.
		assertBatchMatchesSingle(t, scripts, "errpos.p", point.Logging, []*point.Point{mk(true)}, nil)
		assertBatchMatchesSingle(t, scripts, "errpos.p", point.Logging, []*point.Point{mk(true), mk(true), mk(true)}, nil)
		assertBatchMatchesSingle(t, scripts, "errpos.p", point.Logging, []*point.Point{mk(true), mk(false), mk(true), mk(false), mk(true)}, nil)
		assertBatchMatchesSingle(t, scripts, "errpos.p", point.Logging, []*point.Point{mk(false), mk(false), mk(true)}, nil)
	})
}

func TestRunBatchBuiltinPanicIsolation(t *testing.T) {
	ts := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	callMap := make(map[string]plruntime.FuncCall, len(funcs.FuncsMap)+2)
	checkMap := make(map[string]plruntime.FuncCheck, len(funcs.FuncsCheckMap)+2)
	for k, v := range funcs.FuncsMap {
		callMap[k] = v
	}
	for k, v := range funcs.FuncsCheckMap {
		checkMap[k] = v
	}

	callMap["boom_if"] = func(ctx *plruntime.Task, expr *ast.CallExpr) *errchain.PlError {
		val, _, err := plruntime.RunStmt(ctx, expr.Param[0])
		if err != nil {
			return err
		}
		if b, ok := val.(bool); ok && b {
			panic("injected builtin panic")
		}
		return nil
	}
	checkMap["boom_if"] = func(ctx *plruntime.Task, expr *ast.CallExpr) *errchain.PlError {
		if len(expr.Param) != 1 {
			return plruntime.NewRunError(ctx, "boom_if expects 1 arg", expr.NamePos)
		}
		return nil
	}

	// Rogue builtin that mutates IPDB on the host point on point 0 to verify
	// RunBatchWithEnv restores batch-constant env for point 1.
	callMap["clobber_ipdb"] = func(ctx *plruntime.Task, expr *ast.CallExpr) *errchain.PlError {
		if pt, ok := ctx.InData().(ptinput.PlInputPt); ok {
			pt.SetIPDB(nil)
		}
		return nil
	}
	checkMap["clobber_ipdb"] = func(ctx *plruntime.Task, expr *ast.CallExpr) *errchain.PlError {
		return nil
	}

	t.Run("panic_in_root_and_child_script_isolated", func(t *testing.T) {
		scripts, errs := platypus.NewScripts(
			map[string]string{
				"child.p": `
add_key(child_prefix, "ok")
boom_if(panic_child == true)
add_key(child_after, "ok")
`,
				"main.p": `
local_tmp = "pt_" + id
add_key(prefix_id, local_tmp)
create_point("sub_p", {"id": id}, {"v": 1})
if panic_root == true {
    boom_if(true)
}
if call_child == true {
    use("child.p")
}
add_key(completed, local_tmp)
`,
			},
			lang.WithCat(point.Logging),
			lang.WithBackend(lang.BackendVM),
			lang.WithFn(callMap, checkMap),
		)
		require.Empty(t, errs)
		sc := scripts["main.p"]
		defer sc.Cleanup()

		mk := func(id string, pRoot, pChild, callChild bool) *point.Point {
			return point.NewPoint("svc", point.NewKVs(map[string]any{
				"id":          id,
				"panic_root":  pRoot,
				"panic_child": pChild,
				"call_child":  callChild,
			}), point.WithTime(ts))
		}

		pts := []*point.Point{
			mk("0", true, false, false),
			mk("1", false, false, true),
			mk("2", false, true, true),
			mk("3", false, false, false),
		}

		res := sc.RunBatch(pts, nil, nil)
		assert.Equal(t, 4, res.Processed)
		assert.Equal(t, 2, res.Errors)
		assert.Equal(t, 0, res.Dropped)
		require.Len(t, res.Kept, 4)
		require.Len(t, res.SubPoints, 4)

		// Point 0 panicked in root: prefix committed, completed missing.
		assert.Equal(t, "pt_0", pts[0].Get("prefix_id"))
		assert.Nil(t, pts[0].Get("completed"))

		// Point 1 ran right after root panic: zero leaked state, child succeeded.
		assert.Equal(t, "pt_1", pts[1].Get("prefix_id"))
		assert.Equal(t, "ok", pts[1].Get("child_prefix"))
		assert.Equal(t, "ok", pts[1].Get("child_after"))
		assert.Equal(t, "pt_1", pts[1].Get("completed"))

		// Point 2 panicked inside use("child.p"): root + child prefix committed, after missing.
		assert.Equal(t, "pt_2", pts[2].Get("prefix_id"))
		assert.Equal(t, "ok", pts[2].Get("child_prefix"))
		assert.Nil(t, pts[2].Get("child_after"))
		assert.Nil(t, pts[2].Get("completed"))

		// Point 3 ran right after child panic: zero leaked refProgs/locals.
		assert.Equal(t, "pt_3", pts[3].Get("prefix_id"))
		assert.Nil(t, pts[3].Get("child_prefix"))
		assert.Equal(t, "pt_3", pts[3].Get("completed"))
	})

	t.Run("custom_builtin_mutating_ipdb_does_not_leak_to_next_point", func(t *testing.T) {
		scripts, errs := platypus.NewScripts(
			map[string]string{
				"env.p": `
if clobber == true {
    clobber_ipdb()
}
geoip(client_ip)
`,
			},
			lang.WithCat(point.Logging),
			lang.WithBackend(lang.BackendVM),
			lang.WithFn(callMap, checkMap),
		)
		require.Empty(t, errs)
		sc := scripts["env.p"]
		defer sc.Cleanup()

		pt0 := point.NewPoint("access", point.NewKVs(map[string]any{"clobber": true, "client_ip": "1.2.3.4"}), point.WithTime(ts))
		pt1 := point.NewPoint("access", point.NewKVs(map[string]any{"clobber": false, "client_ip": "1.2.3.4"}), point.WithTime(ts))
		res := sc.RunBatchWithEnv([]*point.Point{pt0, pt1}, nil, nil, platypus.BatchEnv{
			IPDB: &mockBatchIPDB{},
		})
		require.Equal(t, 2, res.Processed)
		require.Equal(t, 0, res.Errors)
		assert.Nil(t, pt0.Get("city"), "point 0 clobbered its own ipdb before geoip")
		assert.Equal(t, "Hangzhou", pt1.Get("city"), "point 1 must still have fresh batch IPDB")
		assert.Equal(t, "CN", pt1.Get("country"))
	})
}

func TestRunBatchFuelAndSignalIsolation(t *testing.T) {
	ts := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	t.Run("fuel_exhaustion_on_point_i_does_not_leak_to_point_i_plus_1", func(t *testing.T) {
		scripts, errs := platypus.NewScripts(
			map[string]string{
				"fuel.p": `
add_key(started, true)
total = 0
for i = 0; i < iters; i += 1 {
    total += 1
}
add_key(total, total)
`,
			},
			lang.WithCat(point.Logging),
			lang.WithBackend(lang.BackendVM),
		)
		require.Empty(t, errs)
		sc := scripts["fuel.p"]
		defer sc.Cleanup()

		mk := func(n int64) *point.Point {
			return point.NewPoint("m", point.NewKVs(map[string]any{"iters": n}), point.WithTime(ts))
		}
		pts := []*point.Point{mk(10000), mk(5), mk(10000), mk(7)}
		res := sc.RunBatchWithEnv(pts, nil, nil, platypus.BatchEnv{Fuel: 100})

		assert.Equal(t, 4, res.Processed)
		assert.Equal(t, 2, res.Errors)
		require.Len(t, res.Kept, 4)

		// Points 0 and 2 hit ErrFuelExhausted after writing started=true (CommitPrefixError).
		assert.Equal(t, true, pts[0].Get("started"))
		assert.Nil(t, pts[0].Get("total"))
		assert.Equal(t, true, pts[2].Get("started"))
		assert.Nil(t, pts[2].Get("total"))

		// Points 1 and 3 received fresh Fuel budgets and finished cleanly.
		assert.Equal(t, int64(5), pts[1].Get("total"))
		assert.Equal(t, int64(7), pts[3].Get("total"))
	})

	t.Run("signal_triggered_on_point_0_reset_before_point_1", func(t *testing.T) {
		scripts, errs := platypus.NewScripts(
			map[string]string{
				"sig.p": `
add_key(before_loop, true)
for i = 0; i < 100; i += 1 {
    x = i
}
add_key(after_loop, true)
`,
			},
			lang.WithCat(point.Logging),
			lang.WithBackend(lang.BackendVM),
		)
		require.Empty(t, errs)
		sc := scripts["sig.p"]
		defer sc.Cleanup()

		// 1. Pre-triggered one-shot signal fires at VM entry on point 0 (before
		// any statement executes), then resets cleanly so point 1 runs fully.
		flappingSig := &oneShotSignal{}
		flappingSig.remainingTrue.Store(1)
		pt0 := point.NewPoint("m", point.NewKVs(map[string]any{"message": "0"}), point.WithTime(ts))
		pt1 := point.NewPoint("m", point.NewKVs(map[string]any{"message": "1"}), point.WithTime(ts))
		res := sc.RunBatch([]*point.Point{pt0, pt1}, flappingSig, nil)

		assert.Equal(t, 2, res.Processed)
		assert.Equal(t, 0, res.Errors)
		assert.Nil(t, pt0.Get("before_loop"), "point 0 should exit immediately at entry on pre-triggered signal")
		assert.Nil(t, pt0.Get("after_loop"), "point 0 should exit early on triggered signal")
		assert.Equal(t, true, pt1.Get("before_loop"))
		assert.Equal(t, true, pt1.Get("after_loop"), "point 1 must not see stale exited state from point 0")

		// 2. Mid-execution signal (false at entry, true on 2nd check after before_loop,
		// false thereafter) preserves prefix mutation on point 0 and resets before point 1.
		midSig := &nthCallSignal{triggerOnCall: 2}
		ptMid0 := point.NewPoint("m", point.NewKVs(map[string]any{"message": "m0"}), point.WithTime(ts))
		ptMid1 := point.NewPoint("m", point.NewKVs(map[string]any{"message": "m1"}), point.WithTime(ts))
		resMid := sc.RunBatch([]*point.Point{ptMid0, ptMid1}, midSig, nil)
		assert.Equal(t, 2, resMid.Processed)
		assert.Equal(t, 0, resMid.Errors)
		assert.Equal(t, true, ptMid0.Get("before_loop"))
		assert.Nil(t, ptMid0.Get("after_loop"), "point 0 should exit mid-script on triggered signal")
		assert.Equal(t, true, ptMid1.Get("before_loop"))
		assert.Equal(t, true, ptMid1.Get("after_loop"), "point 1 must not see stale exited state from point 0")

		// 3. Permanently triggered signal cancels all points cleanly.
		alwaysOn := &fixedSignal{triggered: true}
		pt2 := point.NewPoint("m", point.NewKVs(map[string]any{"message": "2"}), point.WithTime(ts))
		pt3 := point.NewPoint("m", point.NewKVs(map[string]any{"message": "3"}), point.WithTime(ts))
		res2 := sc.RunBatch([]*point.Point{pt2, pt3}, alwaysOn, nil)
		assert.Equal(t, 2, res2.Processed)
		assert.Equal(t, 0, res2.Errors)
		assert.Nil(t, pt2.Get("before_loop"))
		assert.Nil(t, pt2.Get("after_loop"))
		assert.Nil(t, pt3.Get("before_loop"))
		assert.Nil(t, pt3.Get("after_loop"))
	})
}

type nthCallSignal struct {
	calls         atomic.Int32
	triggerOnCall int32
}

func (s *nthCallSignal) ExitSignal() bool {
	return s.calls.Add(1) == s.triggerOnCall
}

type oneShotSignal struct {
	remainingTrue atomic.Int32
}

func (s *oneShotSignal) ExitSignal() bool {
	for {
		cur := s.remainingTrue.Load()
		if cur <= 0 {
			return false
		}
		if s.remainingTrue.CompareAndSwap(cur, cur-1) {
			return true
		}
	}
}

func TestRunBatchWave1Parity(t *testing.T) {
	ts := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	script := `
fn classify(code int, n int) -> (int, str) {
    acc = 0
    i = 0
    while i < n {
        acc += i + 1
        i += 1
    }
    if code >= 500 {
        return acc, "error"
    } elif code >= 400 {
        return acc, "warning"
    }
    return acc, "info"
}

if mode == "drop" {
    drop()
} elif mode == "exit" {
    add_key(exited, true)
    exit()
} elif mode == "err" {
    add_key(prefix, "yes")
    a = [1]
    bad = a[10]
}

s, lvl = classify(status_code ?? 200, steps ?? 5)
add_key(score, s)
add_key(level, lvl)
eff_env = deploy_env ?? "default"
set_tag(env, eff_env)
`
	scripts, errs := platypus.NewScripts(
		map[string]string{"w1.p": script},
		lang.WithCat(point.Logging),
		lang.WithBackend(lang.BackendVM),
		lang.WithLanguageABI(parser.LanguageABIWave1),
	)
	require.Empty(t, errs)
	sc := scripts["w1.p"]
	defer sc.Cleanup()

	templatePts := []*point.Point{
		point.NewPoint("svc", point.NewKVs(map[string]any{"status_code": int64(503), "steps": int64(10), "deploy_env": "prod"}), point.WithTime(ts)),
		point.NewPoint("svc", point.NewKVs(map[string]any{"mode": "drop"}), point.WithTime(ts)),
		point.NewPoint("svc", point.NewKVs(map[string]any{"mode": "exit"}), point.WithTime(ts)),
		point.NewPoint("svc", point.NewKVs(map[string]any{"mode": "err"}), point.WithTime(ts)),
		nil,
		point.NewPoint("svc", point.NewKVs(map[string]any{"status_code": int64(404)}), point.WithTime(ts)),
	}

	singlePts := cloneTestPoints(templatePts)
	batchPts := cloneTestPoints(templatePts)

	singleSnaps, sProc, sDrop, sErr, _ := runSingleAll(t, sc, point.Logging, singlePts, nil)
	batchRes := sc.RunBatch(batchPts, nil, nil)

	assert.Equal(t, sProc, batchRes.Processed)
	assert.Equal(t, sDrop, batchRes.Dropped)
	assert.Equal(t, sErr, batchRes.Errors)
	for i := range templatePts {
		if templatePts[i] == nil {
			continue
		}
		wrap := ptinput.PtWrap(point.Logging, batchPts[i])
		assert.Equal(t, singleSnaps[i].tags, wrap.Tags(), "Wave1 point %d tags", i)
		assert.Equal(t, singleSnaps[i].fields, wrap.Fields(), "Wave1 point %d fields", i)
	}
}

func TestRunBatchShadowOracle(t *testing.T) {
	ts := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	t.Run("pure_and_point_scripts_shadow_zero_mismatches", func(t *testing.T) {
		scripts, errs := platypus.NewScripts(
			map[string]string{
				"shadow.p": `
json(_, status, status_code)
cast(status_code, "int")
if status_code == 999 {
    a = [1]
    x = a[9]
} elif status_code >= 500 {
    add_key(level, "error")
    create_point("alert_m", {"lvl": "error"}, {"c": 1})
} elif status_code == 204 {
    drop()
} else {
    add_key(level, "info")
}
set_tag(env, "prod")
`,
			},
			lang.WithCat(point.Logging),
			lang.WithBackend(lang.BackendShadowOracle),
		)
		require.Empty(t, errs)
		sc := scripts["shadow.p"]
		defer sc.Cleanup()

		mk := func(code string) *point.Point {
			return point.NewPoint("svc", point.NewKVs(map[string]any{
				"message": fmt.Sprintf(`{"status":"%s"}`, code),
			}), point.WithTime(ts))
		}
		pts := []*point.Point{mk("503"), nil, mk("204"), mk("999"), mk("200")}
		res := sc.RunBatch(pts, nil, nil)

		assert.Equal(t, 4, res.Processed)
		assert.Equal(t, 1, res.Dropped)
		assert.Equal(t, 1, res.Errors)
		assert.Len(t, res.Kept, 3)
		assert.Len(t, res.SubPoints, 1)
		assert.Equal(t, uint64(0), sc.ShadowMismatches())
	})

	t.Run("shadow_oracle_with_fuel_skips_fuel_exhausted_mismatch", func(t *testing.T) {
		scripts, errs := platypus.NewScripts(
			map[string]string{
				"shadow_fuel.p": `
add_key(started, true)
total = 0
for i = 0; i < iters; i += 1 {
    total += 1
}
add_key(total, total)
`,
			},
			lang.WithCat(point.Logging),
			lang.WithBackend(lang.BackendShadowOracle),
		)
		require.Empty(t, errs)
		sc := scripts["shadow_fuel.p"]
		defer sc.Cleanup()

		pts := []*point.Point{
			point.NewPoint("m", point.NewKVs(map[string]any{"iters": int64(10000)}), point.WithTime(ts)),
			point.NewPoint("m", point.NewKVs(map[string]any{"iters": int64(5)}), point.WithTime(ts)),
		}
		res := sc.RunBatchWithEnv(pts, nil, nil, platypus.BatchEnv{Fuel: 100})
		assert.Equal(t, 2, res.Processed)
		assert.Equal(t, 1, res.Errors)
		assert.Equal(t, int64(5), pts[1].Get("total"))
		assert.Equal(t, uint64(0), sc.ShadowMismatches(), "Fuel-exhausted points must not count as spurious shadow mismatches")
	})

	t.Run("side_effect_script_skips_duplicate_shadow_writes", func(t *testing.T) {
		var uploaded []*point.Point
		scripts, errs := platypus.NewScripts(
			map[string]string{
				"agg.p": `
agg_create("batch_agg", on_count=100, keep_value=false)
agg_metric("batch_agg", "cnt", "sum", ["svc"], "v")
add_key(ok, true)
`,
			},
			lang.WithCat(point.Logging),
			lang.WithBackend(lang.BackendShadowOracle),
			lang.WithAggBkt(func(_ point.Category, _ string, d any) error {
				uploaded = append(uploaded, d.([]*point.Point)...)
				return nil
			}, nil),
		)
		require.Empty(t, errs)
		sc := scripts["agg.p"]

		pts := []*point.Point{
			point.NewPoint("svc", point.NewKVs(map[string]any{"v": int64(2)}).SetTag("svc", "api"), point.WithTime(ts)),
			point.NewPoint("svc", point.NewKVs(map[string]any{"v": int64(3)}).SetTag("svc", "api"), point.WithTime(ts)),
		}
		res := sc.RunBatch(pts, nil, nil)
		require.Equal(t, 2, res.Processed)
		require.Equal(t, 0, res.Errors)
		sc.Cleanup()

		require.Len(t, uploaded, 1)
		assert.Equal(t, float64(5), uploaded[0].Get("cnt"), "RunBatch ShadowOracle must not duplicate agg_metric writes")
	})
}

func TestRunBatchConcurrentRaceStress(t *testing.T) {
	ts := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	scripts, errs := platypus.NewScripts(
		map[string]string{
			"child.p": `
add_key(child_seen, id)
if kind == "child_exit" {
    exit()
}
add_key(child_done, id)
`,
			"stress.p": `
tmp_local = id * 10
m = {"id": id, "val": tmp_local}
if kind == "drop" {
    drop()
} elif kind == "exit" {
    add_key(early, id)
    exit()
} elif kind == "err" {
    add_key(prefix_id, id)
    arr = [1]
    bad = arr[5]
} elif kind == "sub" {
    create_point("derived", {"id": cast_id}, {"v": tmp_local})
}
use("child.p")
add_key(out_val, m["val"])
set_tag(worker_tag, tag_in)
`,
		},
		lang.WithCat(point.Logging),
		lang.WithNS(constants.NSDefault),
		lang.WithBackend(lang.BackendVM),
	)
	require.Empty(t, errs)
	sc := scripts["stress.p"]
	defer sc.Cleanup()

	const (
		goroutines = 16
		batches    = 40
	)
	kinds := []string{"normal", "drop", "exit", "err", "sub", "child_exit", "normal", "normal"}

	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			for b := 0; b < batches; b++ {
				pts := make([]*point.Point, 0, len(kinds)+1)
				for idx, kind := range kinds {
					if idx == 3 {
						pts = append(pts, nil)
					}
					id := int64(gid*10000 + b*100 + idx)
					tagVal := fmt.Sprintf("g%d_b%d_%d", gid, b, idx)
					pts = append(pts, point.NewPoint("stress", point.NewKVs(map[string]any{
						"id":      id,
						"cast_id": fmt.Sprintf("%d", id),
						"kind":    kind,
						"tag_in":  tagVal,
					}), point.WithTime(ts)))
				}

				res := sc.RunBatch(pts, nil, nil)
				assert.Equal(t, len(kinds), res.Processed)
				assert.Equal(t, 1, res.Dropped)
				assert.Equal(t, 1, res.Errors)
				assert.Len(t, res.Kept, len(kinds)-1)
				assert.Len(t, res.SubPoints, 1)

				// Spot-check per-point isolation on every point in the batch.
				ptIdx := 0
				for _, pt := range pts {
					if pt == nil {
						continue
					}
					kind := kinds[ptIdx]
					id := int64(gid*10000 + b*100 + ptIdx)
					tagVal := fmt.Sprintf("g%d_b%d_%d", gid, b, ptIdx)
					ptIdx++

					switch kind {
					case "normal", "sub":
						assert.Equal(t, id*10, pt.Get("out_val"))
						assert.Equal(t, id, pt.Get("child_seen"))
						assert.Equal(t, id, pt.Get("child_done"))
						assert.Equal(t, tagVal, pt.GetTag("worker_tag"))
						assert.Nil(t, pt.Get("early"))
						assert.Nil(t, pt.Get("prefix_id"))
					case "exit":
						assert.Equal(t, id, pt.Get("early"))
						assert.Nil(t, pt.Get("out_val"))
						assert.Nil(t, pt.Get("child_seen"))
					case "err":
						assert.Equal(t, id, pt.Get("prefix_id"))
						assert.Nil(t, pt.Get("out_val"))
						assert.Nil(t, pt.Get("child_seen"))
					case "child_exit":
						assert.Equal(t, id, pt.Get("child_seen"))
						assert.Nil(t, pt.Get("child_done"))
						assert.Equal(t, id*10, pt.Get("out_val"))
					}
				}
			}
		}(g)
	}
	wg.Wait()
}
