// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/pipeline-go/ptinput/ipdb/ipip"
	"github.com/GuanceCloud/pipeline-go/ptinput/plcache"
	"github.com/GuanceCloud/pipeline-go/ptinput/plmap"
	"github.com/GuanceCloud/pipeline-go/ptinput/ptwindow"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreatePoint(t *testing.T) {
	tn := time.Now()
	cases := []struct {
		name, in string
		allPl    map[string]string
		outkey   string
		expect   []ptinput.PlInputPt
		fail     bool
	}{
		{
			name: "default",
			in:   `{"a": "1", "b": 2, "c": {"d" : "x1"}}`,
			allPl: map[string]string{
				"main.p": `
			d = load_json(_)
			r = {}
			for x in d["c"] {
				r[x] = d["c"][x]
			}
			r["b"] = d["b"]
			create_point("n1", {"a": d["a"]}, r)
			`,
			},
			outkey: "abc",
			expect: []ptinput.PlInputPt{
				ptinput.NewPlPt(point.Metric, "n1", map[string]string{
					"a": "1",
				}, map[string]any{
					"d": "x1",
					"b": float64(2.0),
				}, tn),
			},
		},
		{
			name: "default-use",
			in:   `{"a": "1", "b": 2, "c": {"d" : "x1"}}`,
			allPl: map[string]string{
				"main.p": `
			d = load_json(_)
			r = {}
			for x in d["c"] {
				r[x] = d["c"][x]
			}
			r["b"] = d["b"]
			create_point("n1", {"a": d["a"]}, r, category="M",after_use="abc.p")
			`,
				"abc.p": `add_key("aa", 1)`,
			},
			outkey: "abc",
			expect: []ptinput.PlInputPt{
				ptinput.NewPlPt(point.Metric, "n1", map[string]string{
					"a": "1",
				}, map[string]any{
					"d":  "x1",
					"b":  float64(2.0),
					"aa": int64(1),
				}, tn),
			},
		},
		{
			name: "default-use",
			in:   `{"a": "1", "b": 2, "c": {"d" : "x1"}}`,
			allPl: map[string]string{
				"main.p": `
			d = load_json(_)
			r = {}
			for x in d["c"] {
				r[x] = d["c"][x]
			}
			r["b"] = d["b"]
			create_point("n1", {"a": d["a"]}, r, ts = 1, after_use="abc.p")
			`,
				"abc.p": `add_key("aa", 1)`,
			},
			outkey: "abc",
			expect: []ptinput.PlInputPt{
				ptinput.NewPlPt(point.Metric, "n1", map[string]string{
					"a": "1",
				}, map[string]any{
					"d":  "x1",
					"b":  float64(2.0),
					"aa": int64(1),
				}, time.Unix(0, 1)),
			},
		},
		{
			name: "failed-use",
			in:   `{"a": "1", "b": 2, "c": {"d" : "x1"}}`,
			allPl: map[string]string{
				"main.p": `
			d = load_json(_)
			r = {}
			for x in d["c"] {
				r[x] = d["c"][x]
			}
			r["b"] = d["b"]
			create_point("n1", {"a": d["a"]}, r, after_use="absc.p")
			`,
				"abc.p": `add_key("aa", 1)`,
			},
			outkey: "abc",
			fail:   true,
			expect: []ptinput.PlInputPt{
				ptinput.NewPlPt(point.Metric, "n1", map[string]string{
					"a": "1",
				}, map[string]any{
					"d":  "x1",
					"b":  float64(2.0),
					"aa": int64(1),
				}, tn),
			},
		},
		{
			name: "L",
			in:   `{"a": "1", "b": 2, "c": {"d" : "x1"}}`,
			allPl: map[string]string{
				"main.p": `
			d = load_json(_)
			r = {}
			for x in d["c"] {
				r[x] = d["c"][x]
			}
			r["b"] = d["b"]
			create_point("n1", {"a": d["a"]}, r)
			create_point("n1", {"a": d["a"]}, r, category="L")
			create_point("n1", {"a": d["a"]}, r, category="M")
			create_point("n1", {"a": d["a"]}, r, category="T")
			create_point("n1", {"a": d["a"]}, r, category="R")
			create_point("n1", {"a": d["a"]}, r, category="N")
			create_point("n1", {"a": d["a"]}, r, category="O")
			create_point("n1", {"a": d["a"]}, r, category="CO")
			create_point("n1", {"a": d["a"]}, r, category="S")
			`,
			},
			outkey: "abc",
			expect: []ptinput.PlInputPt{
				ptinput.NewPlPt(point.Metric, "n1", map[string]string{
					"a": "1",
				}, map[string]any{
					"d": "x1",
					"b": float64(2.0),
				}, tn),
				ptinput.NewPlPt(point.Logging, "n1", map[string]string{
					"a": "1",
				}, map[string]any{
					"d": "x1",
					"b": float64(2.0),
				}, tn),
				ptinput.NewPlPt(point.Metric, "n1", map[string]string{
					"a": "1",
				}, map[string]any{
					"d": "x1",
					"b": float64(2.0),
				}, tn),
				ptinput.NewPlPt(point.Tracing, "n1", map[string]string{
					"a": "1",
				}, map[string]any{
					"d": "x1",
					"b": float64(2.0),
				}, tn),
				ptinput.NewPlPt(point.RUM, "n1", map[string]string{
					"a": "1",
				}, map[string]any{
					"d": "x1",
					"b": float64(2.0),
				}, tn),
				ptinput.NewPlPt(point.Network, "n1", map[string]string{
					"a": "1",
				}, map[string]any{
					"d": "x1",
					"b": float64(2.0),
				}, tn),
				ptinput.NewPlPt(point.Object, "n1", map[string]string{
					"a": "1",
				}, map[string]any{
					"d": "x1",
					"b": float64(2.0),
				}, tn),
				ptinput.NewPlPt(point.CustomObject, "n1", map[string]string{
					"a": "1",
				}, map[string]any{
					"d": "x1",
					"b": float64(2.0),
				}, tn),
				ptinput.NewPlPt(point.Security, "n1", map[string]string{
					"a": "1",
				}, map[string]any{
					"d": "x1",
					"b": float64(2.0),
				}, tn),
			},
		},
		{
			name: "L",
			in:   `{"a": "1", "b": 2, "c": {"d" : "x1"}}`,
			allPl: map[string]string{
				"main.p": `
				d = load_json(_)
				r = {}
				for x in d["c"] {
					r[x] = d["c"][x]
				}
				r["b"] = d["b"]
				create_point("n1", {"a": d["a"]}, r)
				create_point("n1", {"a": d["a"]}, r, category="logging")
				create_point("n1", {"a": d["a"]}, r, category="metric")
				create_point("n1", {"a": d["a"]}, r, category="tracing")
				create_point("n1", {"a": d["a"]}, r, category="rum")
				create_point("n1", {"a": d["a"]}, r, category="network")
				create_point("n1", {"a": d["a"]}, r, category="object")
				create_point("n1", {"a": d["a"]}, r, category="custom_object")
				create_point("n1", {"a": d["a"]}, r, category="security")
				`,
			},
			outkey: "abc",
			expect: []ptinput.PlInputPt{
				ptinput.NewPlPt(point.Metric, "n1", map[string]string{
					"a": "1",
				}, map[string]any{
					"d": "x1",
					"b": float64(2.0),
				}, tn),
				ptinput.NewPlPt(point.Logging, "n1", map[string]string{
					"a": "1",
				}, map[string]any{
					"d": "x1",
					"b": float64(2.0),
				}, tn),
				ptinput.NewPlPt(point.Metric, "n1", map[string]string{
					"a": "1",
				}, map[string]any{
					"d": "x1",
					"b": float64(2.0),
				}, tn),
				ptinput.NewPlPt(point.Tracing, "n1", map[string]string{
					"a": "1",
				}, map[string]any{
					"d": "x1",
					"b": float64(2.0),
				}, tn),
				ptinput.NewPlPt(point.RUM, "n1", map[string]string{
					"a": "1",
				}, map[string]any{
					"d": "x1",
					"b": float64(2.0),
				}, tn),
				ptinput.NewPlPt(point.Network, "n1", map[string]string{
					"a": "1",
				}, map[string]any{
					"d": "x1",
					"b": float64(2.0),
				}, tn),
				ptinput.NewPlPt(point.Object, "n1", map[string]string{
					"a": "1",
				}, map[string]any{
					"d": "x1",
					"b": float64(2.0),
				}, tn),
				ptinput.NewPlPt(point.CustomObject, "n1", map[string]string{
					"a": "1",
				}, map[string]any{
					"d": "x1",
					"b": float64(2.0),
				}, tn),
				ptinput.NewPlPt(point.Security, "n1", map[string]string{
					"a": "1",
				}, map[string]any{
					"d": "x1",
					"b": float64(2.0),
				}, tn),
			},
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pls, errs := NewTestingRunner2(tc.allPl)
			if len(errs) != 0 {
				if tc.fail {
					t.Logf("[%d]expect error: %v", idx, errs)
				} else {
					t.Errorf("[%d] failed: %v", idx, errs)
				}
				return
			}
			runner, ok := pls["main.p"]
			if !ok {
				t.Fatal(ok)
			}

			pt := ptinput.NewPlPt(
				point.Logging, "test", nil, map[string]any{"message": tc.in}, tn)
			errR := runScript(runner, pt)

			t.Log(pt.Fields())
			if errR != nil {
				if tc.fail {
					return
				}
				t.Fatal(errR)
			}

			pts := pt.GetSubPoint()

			if len(pts) != len(tc.expect) {
				t.Fatal("len(pt)!= len(tc.expect)")
			}
			for i, pt := range pts {
				expect := tc.expect[i]
				assert.Equal(t, expect.Tags(), pt.Tags())
				assert.Equal(t, expect.Fields(), pt.Fields())
				assert.Equal(t, expect.GetPtName(), pt.GetPtName())
				assert.Equal(t, expect.Category(), pt.Category())
				if !expect.PtTime().IsZero() {
					assert.Equal(t, expect.PtTime(), pt.PtTime())
				}
			}
		})
	}
}

func TestCreatePointPropagatesContextAndErrors(t *testing.T) {
	t.Run("propagates_parent_context_to_after_use", func(t *testing.T) {
		pls, errs := NewTestingRunner2(map[string]string{
			"main.p": `
				cache_set("shared_k", "from_parent", 60)
				create_point("sub_pt", {"t": "v"}, {"f": 1}, after_use="sub.p")
			`,
			"sub.p": `
				v = cache_get("shared_k")
				add_key("from_cache", v)
			`,
		})
		require.Empty(t, errs)

		cache, err := plcache.NewCache(time.Second, 10)
		require.NoError(t, err)
		defer cache.Stop()

		buks := plmap.NewAggBkt(nil, nil)
		defer buks.StopAllBukScanner()

		winPool := ptwindow.NewManager()
		defer winPool.Deprecated()

		db := &ipip.IPIP{}

		pt := ptinput.NewPlPt(point.Logging, "parent", nil, map[string]any{"message": "hi"}, time.Now())
		pt.SetCache(cache)
		pt.SetAggBuckets(buks)
		pt.SetPtWinPool(winPool)
		pt.SetIPDB(db)

		errR := runScript(pls["main.p"], pt)
		require.Nil(t, errR)

		subs := pt.GetSubPoint()
		require.Len(t, subs, 1)
		sub := subs[0]

		v, _, err := sub.Get("from_cache")
		require.NoError(t, err)
		assert.Equal(t, "from_parent", v)
		assert.Equal(t, cache, sub.GetCache())
		assert.Equal(t, buks, sub.GetAggBuckets())
		assert.Equal(t, db, sub.GetIPDB())
		if wp, ok := sub.(interface{ GetPtWinPool() *ptwindow.WindowPool }); ok {
			assert.Equal(t, winPool, wp.GetPtWinPool())
		} else {
			t.Fatal("sub-point missing GetPtWinPool")
		}
	})

	t.Run("non_string_name_reports_actual_type", func(t *testing.T) {
		runner, err := NewTestingRunner(`create_point(123, {}, {})`)
		require.NoError(t, err)

		pt := ptinput.NewPlPt(point.Logging, "parent", nil, map[string]any{"message": ""}, time.Now())
		errR := runScript(runner, pt)
		require.NotNil(t, errR)
		assert.Contains(t, errR.Error(), "got int64")
	})

	t.Run("propagates_stmt_runtime_error", func(t *testing.T) {
		// cache_get(123) triggers a runtime error when evaluating tags argument.
		runner, err := NewTestingRunner(`create_point("n1", cache_get(123), {})`)
		require.NoError(t, err)

		pt := ptinput.NewPlPt(point.Logging, "parent", nil, map[string]any{"message": ""}, time.Now())
		errR := runScript(runner, pt)
		require.NotNil(t, errR)
	})
}
