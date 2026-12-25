// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package funcs

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/pipeline-go/ptinput/plcache"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCacheConcurrentCompositeMutationNoRace(t *testing.T) {
	c, err := plcache.NewCache(time.Minute, 1000)
	require.NoError(t, err)
	defer c.Stop()

	seedRunner, err := NewTestingRunner(`cache_set("shared_map", {"k": "orig"}, 60)`)
	require.NoError(t, err)
	seedPt := ptinput.NewPlPt(point.Logging, "svc", nil, map[string]any{"message": "seed"}, time.Now())
	seedPt.SetCache(c)
	require.Nil(t, seedRunner.Run(seedPt, nil))

	mutateScript := `
m = cache_get("shared_map")
m["k"] = "mutated_local"
m["extra"] = 123
add_key(local_val, m["k"])
`
	runner, err := NewTestingRunner(mutateScript)
	require.NoError(t, err)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				pt := ptinput.NewPlPt(point.Logging, "svc", nil, map[string]any{"message": "run"}, time.Now())
				pt.SetCache(c)
				assert.Nil(t, runner.Run(pt, nil))
				assert.Equal(t, "mutated_local", pt.Fields()["local_val"])
			}
		}()
	}
	wg.Wait()

	// Cached original map must remain unmodified despite concurrent caller mutations.
	checkRunner, err := NewTestingRunner(`m = cache_get("shared_map"); add_key(v, m["k"])`)
	require.NoError(t, err)
	checkPt := ptinput.NewPlPt(point.Logging, "svc", nil, map[string]any{"message": "check"}, time.Now())
	checkPt.SetCache(c)
	require.Nil(t, checkRunner.Run(checkPt, nil))
	assert.Equal(t, "orig", checkPt.Fields()["v"])
}

func TestHTTPRequestDialContextEnforcesNetFilterAtDialTime(t *testing.T) {
	origPolicy := gNetFilterPolicy.Load()
	defer gNetFilterPolicy.Store(origPolicy)

	ReplaceNetFilter(true, nil, nil)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	for _, addr := range []string{"127.0.0.1:80", "169.254.169.254:80", "10.0.0.1:80", "[::1]:80"} {
		conn, err := policyDialContext(ctx, "tcp", addr)
		if conn != nil {
			_ = conn.Close()
		}
		require.Error(t, err, "expected dial to internal address %s to be blocked", addr)
		assert.Contains(t, err.Error(), "blocked")
	}

	// Empty hostname URLs (including port-only ":8080") must be blocked even when
	// no internal/whitelist filter policy is enabled.
	for _, badURL := range []string{"http://:8080/secret", "http://user@:8080/secret", "http:///missing-host", "https://:443/x"} {
		assert.True(t, filterURLWithLookup(badURL, false, nil, nil, nil), "expected %q to be blocked", badURL)
	}
}

func TestReplaceAndBase64OutputSizeBounds(t *testing.T) {
	t.Run("replace_expansion_bounded", func(t *testing.T) {
		bigRepl := strings.Repeat("X", 100*1024) // 100 KiB per match
		runner, err := NewTestingRunner(`replace(message, "a", "` + bigRepl + `")`)
		require.NoError(t, err)
		pt := ptinput.NewPlPt(point.Logging, "svc", nil, map[string]any{
			"message": strings.Repeat("a", 200), // would expand to 20 MiB > 16 MiB
		}, time.Now())
		err = runner.Run(pt, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds max size")
	})

	t.Run("replace_zero_width_1byte_expansion_bounded", func(t *testing.T) {
		runner, err := NewTestingRunner(`replace(message, "", "X")`)
		require.NoError(t, err)
		pt := ptinput.NewPlPt(point.Logging, "svc", nil, map[string]any{
			"message": strings.Repeat("a", 9<<20), // would expand to 18 MiB + 1 > 16 MiB
		}, time.Now())
		err = runner.Run(pt, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds max size")
	})

	t.Run("replace_brace_wrapped_backref_bomb_bounded", func(t *testing.T) {
		repl := "${x" + strings.Repeat("$0", 1000) + "}"
		runner, err := NewTestingRunner(`replace(message, ".*", "` + repl + `")`)
		require.NoError(t, err)
		pt := ptinput.NewPlPt(point.Logging, "svc", nil, map[string]any{
			"message": strings.Repeat("a", 1<<20), // would expand to ~1 GiB
		}, time.Now())
		err = runner.Run(pt, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds max size")
	})

	t.Run("b64enc_output_bounded", func(t *testing.T) {
		runner, err := NewTestingRunner(`b64enc(message)`)
		require.NoError(t, err)
		pt := ptinput.NewPlPt(point.Logging, "svc", nil, map[string]any{
			"message": strings.Repeat("A", 13<<20), // EncodedLen > 17 MiB > 16 MiB
		}, time.Now())
		err = runner.Run(pt, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds max size")
	})

	t.Run("b64dec_output_bounded", func(t *testing.T) {
		runner, err := NewTestingRunner(`b64dec(message)`)
		require.NoError(t, err)
		pt := ptinput.NewPlPt(point.Logging, "svc", nil, map[string]any{
			"message": strings.Repeat("AAAA", 6<<20), // DecodedLen = 18 MiB > 16 MiB
		}, time.Now())
		err = runner.Run(pt, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds max size")
	})
}
