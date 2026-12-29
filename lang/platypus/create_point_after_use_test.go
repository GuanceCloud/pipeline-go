// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package platypus_test

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GuanceCloud/pipeline-go/lang"
	"github.com/GuanceCloud/pipeline-go/lang/platypus"
	"github.com/GuanceCloud/pipeline-go/ptinput"
)

func TestCreatePointAfterUseVMParity(t *testing.T) {
	nginxErrLog := `2021/11/10 16:59:53 [error] 16393#0: *17 open() "/usr/local/Cellar/nginx/1.21.3/html/server_status" failed` +
		` (2: No such file or directory), client: 127.0.0.1, server: localhost, request:` +
		` "GET /server_status HTTP/1.1", host: "localhost:8080"`

	scriptsSrc := map[string]string{
		"nginx.p": `
add_pattern("date2", "%{YEAR}[./]%{MONTHNUM}[./]%{MONTHDAY} %{TIME}")
grok(_, "%{date2:time} \\[%{LOGLEVEL:status}\\] %{GREEDYDATA:msg}, client: %{NOTSPACE:client_ip}, server: %{NOTSPACE:server}, request: \"%{DATA:http_method} %{GREEDYDATA:http_url} HTTP/%{NUMBER:http_version}\", host: \"%{NOTSPACE:ip_or_host}\"")
group_in(status, ["error", "crit", "alert", "emerg"], "error")
default_time(time)
create_point("nginx", nil, {"message": _}, category="L", ts=1, after_use="d.p")
`,
		"d.p": `
add_pattern("date2", "%{YEAR}[./]%{MONTHNUM}[./]%{MONTHDAY} %{TIME}")
grok(_, "%{date2:time} \\[%{LOGLEVEL:status}\\] %{GREEDYDATA:msg}, client: %{NOTSPACE:client_ip}, server: %{NOTSPACE:server}, request: \"%{DATA:http_method} %{GREEDYDATA:http_url} HTTP/%{NUMBER:http_version}\", host: \"%{NOTSPACE:ip_or_host}\"")
group_in(status, ["error", "crit", "alert", "emerg"], "error")
default_time(time)
use("b.p")
`,
		"b.p": `add_key(b_p, true)`,
	}

	wantTime := time.Date(2021, 11, 10, 16, 59, 53, 0, time.Local)

	for _, tc := range []struct {
		name    string
		backend lang.EngineBackend
	}{
		{name: "auto", backend: lang.BackendAuto},
		{name: "vm", backend: lang.BackendVM},
		{name: "legacy", backend: lang.BackendLegacy},
		{name: "shadow_oracle", backend: lang.BackendShadowOracle},
	} {
		t.Run(tc.name+"/single", func(t *testing.T) {
			scripts, errs := platypus.NewScripts(
				scriptsSrc,
				lang.WithCat(point.Logging),
				lang.WithBackend(tc.backend),
			)
			require.Empty(t, errs)
			for _, sc := range scripts {
				defer sc.Cleanup()
			}

			sc := scripts["nginx.p"]
			pt := point.NewPoint("nginx", point.NewKVs(map[string]any{"message": nginxErrLog}), point.DefaultLoggingOptions()...)
			plpt := ptinput.PtWrap(point.Logging, pt)

			require.NoError(t, sc.Run(plpt, nil, nil))
			if tc.backend == lang.BackendShadowOracle {
				assert.Zero(t, sc.ShadowMismatches(), "VM and Legacy after_use outputs must match")
			}

			subs := plpt.GetSubPoint()
			require.Len(t, subs, 1)
			sub := subs[0]
			assert.Equal(t, "nginx", sub.GetPtName())
			assert.Equal(t, wantTime.Unix(), sub.PtTime().Unix())
			assert.Equal(t, 0, sub.PtTime().Nanosecond())
			fields := sub.Fields()
			assert.Equal(t, true, fields["b_p"])
			assert.Equal(t, "127.0.0.1", fields["client_ip"])
			assert.Equal(t, "GET", fields["http_method"])
			assert.Equal(t, "/server_status", fields["http_url"])
			assert.Equal(t, "1.1", fields["http_version"])
			assert.Equal(t, "localhost:8080", fields["ip_or_host"])
			assert.Equal(t, "localhost", fields["server"])
			assert.Equal(t, "error", fields["status"])
		})

		t.Run(tc.name+"/batch", func(t *testing.T) {
			scripts, errs := platypus.NewScripts(
				scriptsSrc,
				lang.WithCat(point.Logging),
				lang.WithBackend(tc.backend),
			)
			require.Empty(t, errs)
			for _, sc := range scripts {
				defer sc.Cleanup()
			}

			sc := scripts["nginx.p"]
			pt := point.NewPoint("nginx", point.NewKVs(map[string]any{"message": nginxErrLog}), point.DefaultLoggingOptions()...)
			res := sc.RunBatch([]*point.Point{pt}, nil, nil)
			assert.Equal(t, 0, res.Errors)
			require.Len(t, res.SubPlPts, 1)
			sub := res.SubPlPts[0]
			assert.Equal(t, wantTime.Unix(), sub.PtTime().Unix())
			assert.Equal(t, true, sub.Fields()["b_p"])
			assert.Equal(t, "error", sub.Fields()["status"])
		})
	}
}

func TestCreatePointAfterUseVMEdgeCases(t *testing.T) {
	t.Run("propagates_cache_and_runs_inside_use_helper", func(t *testing.T) {
		scripts, errs := platypus.NewScripts(
			map[string]string{
				"main.p": `
cache_set("k", "from_parent", 60)
use("helper.p")
`,
				"helper.p": `create_point("sub", {"t": "v"}, {"f": 1}, after_use="child.p")`,
				"child.p": `
v = cache_get("k")
add_key("from_cache", v)
`,
			},
			lang.WithCat(point.Logging),
			lang.WithCache(),
			lang.WithBackend(lang.BackendVM),
		)
		require.Empty(t, errs)
		for _, sc := range scripts {
			defer sc.Cleanup()
		}

		pt := point.NewPoint("main", point.NewKVs(map[string]any{"message": "hi"}))
		plpt := ptinput.PtWrap(point.Logging, pt)
		require.NoError(t, scripts["main.p"].Run(plpt, nil, nil))

		subs := plpt.GetSubPoint()
		require.Len(t, subs, 1)
		assert.Equal(t, "from_parent", subs[0].Fields()["from_cache"])
	})

	t.Run("chains_child_runtime_error_and_omits_subpoint", func(t *testing.T) {
		scripts, errs := platypus.NewScripts(
			map[string]string{
				"main.p":  `create_point("sub", {}, {"k": "v"}, after_use="child.p")`,
				"child.p": `cache_get(123)`,
			},
			lang.WithCat(point.Logging),
			lang.WithCache(),
			lang.WithBackend(lang.BackendVM),
		)
		require.Empty(t, errs)
		for _, sc := range scripts {
			defer sc.Cleanup()
		}

		pt := point.NewPoint("main", point.NewKVs(map[string]any{"message": "hi"}))
		plpt := ptinput.PtWrap(point.Logging, pt)
		err := scripts["main.p"].Run(plpt, nil, nil)
		require.Error(t, err)
		var plErr *errchain.PlError
		require.True(t, errors.As(err, &plErr))
		assert.Contains(t, err.Error(), "child.p")
		assert.Contains(t, err.Error(), "main.p")
		assert.Empty(t, plpt.GetSubPoint())
	})

	t.Run("inherits_vm_fuel_limit", func(t *testing.T) {
		scripts, errs := platypus.NewScripts(
			map[string]string{
				"main.p": `create_point("sub", {}, {"k": "v"}, after_use="child.p")`,
				"child.p": `
for i = 0; i < 10000; i += 1 {
    x = i
}
`,
			},
			lang.WithCat(point.Logging),
			lang.WithBackend(lang.BackendVM),
			lang.WithVMFuel(100),
		)
		require.Empty(t, errs)
		for _, sc := range scripts {
			defer sc.Cleanup()
		}

		pt := point.NewPoint("main", point.NewKVs(map[string]any{"message": "hi"}))
		plpt := ptinput.PtWrap(point.Logging, pt)
		err := scripts["main.p"].Run(plpt, nil, nil)
		require.Error(t, err)
		assert.ErrorIs(t, err, vm.ErrFuelExhausted)
		assert.Empty(t, plpt.GetSubPoint())
	})

	t.Run("signal_cancelled_inside_after_use_actually_runs_child_and_drops_subpoint", func(t *testing.T) {
		scripts, errs := platypus.NewScripts(
			map[string]string{
				"main.p": `
create_point("sub", {}, {"k": "v"}, after_use="child.p")
add_key(after, true)
`,
				"child.p": `
cache_set("child_started", "yes", 60)
for i = 0; i < 5000; i += 1 {
    x = i
}
cache_set("child_done", "yes", 60)
`,
			},
			lang.WithCat(point.Logging),
			lang.WithCache(),
			lang.WithBackend(lang.BackendVM),
		)
		require.Empty(t, errs)
		for _, sc := range scripts {
			defer sc.Cleanup()
		}

		// Latch after child.p has entered its loop (signal checked every 64 loop iterations).
		sig := &afterNExitSignal{limit: 10}
		pt := point.NewPoint("main", point.NewKVs(map[string]any{"message": "hi"}))
		plpt := ptinput.PtWrap(point.Logging, pt)
		require.NoError(t, scripts["main.p"].Run(plpt, sig, nil))
		assert.Empty(t, plpt.GetSubPoint())
		assert.Nil(t, pt.Get("after"))
		// Verify child.p actually executed before cancellation and stopped before child_done.
		c := plpt.GetCache()
		require.NotNil(t, c)
		v, ok, err := c.Get("child_started")
		require.NoError(t, err)
		assert.True(t, ok, "child.p should have started executing before loop cancellation")
		assert.NotNil(t, v)
		_, okDone, errDone := c.Get("child_done")
		require.NoError(t, errDone)
		assert.False(t, okDone, "child.p should have been interrupted before reaching child_done")
	})
}

type afterNExitSignal struct {
	calls atomic.Int64
	limit int64
}

func (s *afterNExitSignal) ExitSignal() bool {
	return s.calls.Add(1) >= s.limit
}
