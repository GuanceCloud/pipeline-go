// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pldebug "github.com/GuanceCloud/pipeline-go/pkg/debug"
	"github.com/GuanceCloud/platypus/pkg/inspect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCLI_HelpExcludesMCPAndRejectsMCPSubcommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"help"}, strings.NewReader(""), &stdout, &stderr)
	require.Equal(t, 0, code)
	out := stdout.String()
	assert.Contains(t, out, "inspect")
	assert.Contains(t, out, "run")
	assert.Contains(t, out, "builtins")
	assert.Contains(t, out, "oracle-diff")
	assert.Contains(t, out, "ui")
	assert.NotContains(t, strings.ToLower(out), "mcp")

	stdout.Reset()
	stderr.Reset()
	code = run(context.Background(), []string{"mcp"}, strings.NewReader(""), &stdout, &stderr)
	assert.Equal(t, 2, code)
	assert.Contains(t, stderr.String(), `unknown subcommand "mcp"`)
}

func TestCLI_InspectSubcommand(t *testing.T) {
	t.Run("pipeline_file_valid_and_grok_audit", func(t *testing.T) {
		tmp := filepath.Join(t.TempDir(), "rule.p")
		src := `grok(_, "^%{IPV4:ip} %{WORD:method}$")
user_agent(ua)
`
		require.NoError(t, os.WriteFile(tmp, []byte(src), 0o600))

		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{"inspect", "--profile", "pipeline", tmp}, strings.NewReader(""), &stdout, &stderr)
		require.Equal(t, 0, code, "stderr=%s stdout=%s", stderr.String(), stdout.String())

		var rep pldebug.InspectReport
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &rep))
		assert.True(t, rep.OK)
		assert.Equal(t, "pipeline", rep.Profile)
		require.Len(t, rep.GrokAudit, 1)
		assert.Equal(t, "low", rep.GrokAudit[0].Risk)
	})

	t.Run("fail_on_risk_high_gate", func(t *testing.T) {
		src := `grok(_, "%{IPV6:ip} %{DATA:a} %{DATA:b} %{DATA:c}")`
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{"inspect", "--profile", "pipeline", "--fail-on-risk", "high"}, strings.NewReader(src), &stdout, &stderr)
		assert.Equal(t, 1, code)

		var rep pldebug.InspectReport
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &rep))
		assert.True(t, rep.OK)
		require.Len(t, rep.GrokAudit, 1)
		assert.Contains(t, []string{"high", "critical"}, rep.GrokAudit[0].Risk)
	})

	t.Run("arbiter_stdin_syntax_error", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{"inspect", "--profile", "arbiter"}, strings.NewReader("a = 10 +"), &stdout, &stderr)
		assert.Equal(t, 1, code)

		var rep pldebug.InspectReport
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &rep))
		assert.False(t, rep.OK)
		assert.NotEmpty(t, rep.Diagnostics)
	})

	t.Run("oversized_stdin_and_file_rejected", func(t *testing.T) {
		oversized := strings.Repeat("#", (4<<20)+16)

		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{"inspect", "--profile", "pipeline"}, strings.NewReader(oversized), &stdout, &stderr)
		assert.Equal(t, 2, code)
		assert.Contains(t, stderr.String(), "exceeds")

		tmp := filepath.Join(t.TempDir(), "huge.p")
		require.NoError(t, os.WriteFile(tmp, []byte(oversized), 0o600))
		stdout.Reset()
		stderr.Reset()
		code = run(context.Background(), []string{"inspect", "--profile", "pipeline", tmp}, strings.NewReader(""), &stdout, &stderr)
		assert.Equal(t, 2, code)
		assert.Contains(t, stderr.String(), "exceeds")
	})

	t.Run("arbiter_dynamic_extra_patterns_passes_fail_on_risk_high", func(t *testing.T) {
		src := `pats = {"DYN": "abc-[0-9]+"}
m, ok = grok("abc-1", "^%{DYN:v}$", extra_patterns=pats)`
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{"inspect", "--profile", "arbiter", "--fail-on-risk", "high"}, strings.NewReader(src), &stdout, &stderr)
		assert.Equal(t, 0, code, "stderr=%s stdout=%s", stderr.String(), stdout.String())
	})
}

func TestCLI_BuiltinsSubcommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"builtins"}, strings.NewReader(""), &stdout, &stderr)
	require.Equal(t, 0, code, "stderr=%s", stderr.String())

	var all inspect.ListBuiltinsResult
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &all))
	assert.Equal(t, 120, all.Count)

	stdout.Reset()
	code = run(context.Background(), []string{"builtins", "--profile", "arbiter", "--filter", "dql"}, strings.NewReader(""), &stdout, &stderr)
	require.Equal(t, 0, code)

	var filtered inspect.ListBuiltinsResult
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &filtered))
	assert.GreaterOrEqual(t, filtered.Count, 4)
	for _, b := range filtered.Builtins {
		assert.Equal(t, "arbiter", b.Profile)
	}
}

func TestCLI_RunSubcommand(t *testing.T) {
	t.Run("pipeline_real_builtins_and_diff", func(t *testing.T) {
		dir := t.TempDir()
		scriptPath := filepath.Join(dir, "pipe.p")
		inputPath := filepath.Join(dir, "in.json")
		require.NoError(t, os.WriteFile(scriptPath, []byte(`if grok(_, "^%{IPV4:client_ip} %{INT:status:int}$") {
    set_tag(service, "edge")
}
kv_split(attrs, include_keys=["env"])
`), 0o600))
		require.NoError(t, os.WriteFile(inputPath, []byte(`{"message":"10.0.0.9 200","attrs":"env=prod secret=skip"}`), 0o600))

		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{"run", "--profile", "pipeline", "--input", inputPath, scriptPath}, strings.NewReader(""), &stdout, &stderr)
		require.Equal(t, 0, code, "stderr=%s stdout=%s", stderr.String(), stdout.String())

		var res inspect.RunTraceResult
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &res))
		assert.True(t, res.OK)
		assert.Equal(t, "10.0.0.9", res.Output["client_ip"])
		assert.Equal(t, float64(200), res.Output["status"])
		assert.Equal(t, "prod", res.Output["env"])
		assert.Equal(t, "edge", res.Tags["service"])
		require.NotNil(t, res.Diff)
		assert.Contains(t, res.Diff.Added, "client_ip")
		require.NotNil(t, res.Trace)
		assert.Greater(t, len(res.Trace.Steps), 0)
	})

	t.Run("arbiter_inline_input_and_fuel_limit", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{
			"run", "--profile", "arbiter", "--fuel", "200",
			"--input", `{}`,
		}, strings.NewReader("while true {}"), &stdout, &stderr)
		assert.Equal(t, 1, code)

		var res inspect.RunTraceResult
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &res))
		assert.False(t, res.OK)
		assert.Contains(t, res.Error, "fuel exhausted")
	})
}

func TestCLI_OracleDiffSubcommand(t *testing.T) {
	dir := t.TempDir()
	oldPath := filepath.Join(dir, "old.p")
	newPath := filepath.Join(dir, "new.p")
	inputsPath := filepath.Join(dir, "inputs.json")

	require.NoError(t, os.WriteFile(oldPath, []byte(`if status >= 500 { add_key(level, "error") } else { add_key(level, "ok") }`), 0o600))
	require.NoError(t, os.WriteFile(newPath, []byte(`if status >= 400 { add_key(level, "error") } else { add_key(level, "ok") }`), 0o600))
	require.NoError(t, os.WriteFile(inputsPath, []byte(`[{"status": 503}, {"status": 404}]`), 0o600))

	t.Run("legacy_vs_vm_parity", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{"oracle-diff", "--profile", "pipeline", "--inputs", inputsPath, oldPath}, strings.NewReader(""), &stdout, &stderr)
		require.Equal(t, 0, code, "stderr=%s stdout=%s", stderr.String(), stdout.String())

		var res inspect.OracleDiffResult
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &res))
		assert.True(t, res.OK)
		assert.Equal(t, "legacy_vs_vm", res.Mode)
		assert.Equal(t, 2, res.Matches)
		assert.Equal(t, 0, res.Mismatches)
	})

	t.Run("script_diff_detects_mismatch", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{"oracle-diff", "--profile", "pipeline", "--new-script", newPath, "--inputs", inputsPath, oldPath}, strings.NewReader(""), &stdout, &stderr)
		assert.Equal(t, 1, code)

		var res inspect.OracleDiffResult
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &res))
		assert.True(t, res.OK)
		assert.Equal(t, "script_diff", res.Mode)
		assert.Equal(t, 1, res.Matches)
		assert.Equal(t, 1, res.Mismatches)
	})
}

func TestCLI_UISubcommand(t *testing.T) {
	t.Run("reject_non_loopback", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{"ui", "--addr", "0.0.0.0:8788"}, strings.NewReader(""), &stdout, &stderr)
		assert.Equal(t, 2, code)
		assert.Contains(t, stderr.String(), "non-loopback")
	})

	t.Run("serve_and_shutdown_cleanly", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		errR, errW := io.Pipe()
		done := make(chan int, 1)
		go func() {
			done <- run(ctx, []string{"ui", "--addr", "127.0.0.1:0"}, strings.NewReader(""), io.Discard, errW)
			_ = errW.Close()
		}()

		// Wait for "listening on http://127.0.0.1:<port>" banner.
		line, err := bufio.NewReader(errR).ReadString('\n')
		require.NoError(t, err)
		require.Contains(t, line, "http://127.0.0.1:")

		start := strings.Index(line, "http://")
		rest := line[start:]
		url := strings.Fields(rest)[0]

		client := &http.Client{Timeout: 3 * time.Second}
		resp, err := client.Get(url + "/api/builtins")
		require.NoError(t, err)
		var builtins inspect.ListBuiltinsResult
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&builtins))
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, 120, builtins.Count)

		cancel()
		assert.Equal(t, 0, <-done)
	})
}

func TestCLI_HardenedInspectAndWave1NamedArgs_FE10185(t *testing.T) {
	t.Run("run_wave1_fn_named_args_pipeline_and_arbiter", func(t *testing.T) {
		pipeSrc := `
fn score(base int, mul int = 2, bonus int = 1) -> int {
    return base * mul + bonus
}
add_key(total, score(bonus=7, base=10))
`
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{"run", "--profile", "pipeline", "--input", `{}`}, strings.NewReader(pipeSrc), &stdout, &stderr)
		require.Equal(t, 0, code, "stderr=%s stdout=%s", stderr.String(), stdout.String())

		var pipeRes inspect.RunTraceResult
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &pipeRes))
		assert.True(t, pipeRes.OK)
		assert.Equal(t, float64(27), pipeRes.Output["total"])

		arbSrc := `
fn calc(base int, mul int = 2, bonus int = 5) -> int {
    return base * mul + bonus
}
trigger(result=calc(bonus=7, base=12), status="high")
`
		stdout.Reset()
		stderr.Reset()
		code = run(context.Background(), []string{"run", "--profile", "arbiter", "--input", `{}`}, strings.NewReader(arbSrc), &stdout, &stderr)
		require.Equal(t, 0, code, "stderr=%s stdout=%s", stderr.String(), stdout.String())

		var arbRes inspect.RunTraceResult
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &arbRes))
		assert.True(t, arbRes.OK)
		require.Len(t, arbRes.Triggers, 1)
		assert.Equal(t, float64(31), arbRes.Triggers[0]["result"])
	})

	t.Run("run_respects_canceled_context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		var stdout, stderr bytes.Buffer
		code := run(ctx, []string{"run", "--profile", "arbiter", "--fuel", "100000", "--input", `{}`}, strings.NewReader("while true {}"), &stdout, &stderr)
		assert.Equal(t, 1, code)

		var res inspect.RunTraceResult
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &res))
		assert.False(t, res.OK)
		assert.Equal(t, int64(0), res.FuelUsed)
		assert.Contains(t, res.Error, "canceled")
	})

	t.Run("oracle_diff_detects_tags_vs_fields_mismatch", func(t *testing.T) {
		dir := t.TempDir()
		oldPath := filepath.Join(dir, "old.p")
		newPath := filepath.Join(dir, "new.p")
		require.NoError(t, os.WriteFile(oldPath, []byte(`add_key(env, "prod")`), 0o600))
		require.NoError(t, os.WriteFile(newPath, []byte(`set_tag(env, "prod")`), 0o600))

		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{"oracle-diff", "--profile", "pipeline", "--new-script", newPath, oldPath}, strings.NewReader(""), &stdout, &stderr)
		assert.Equal(t, 1, code)

		var res inspect.OracleDiffResult
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &res))
		assert.True(t, res.OK)
		assert.Equal(t, 0, res.Matches)
		assert.Equal(t, 1, res.Mismatches)
		require.Len(t, res.Cases, 1)
		assert.Contains(t, res.Cases[0].MismatchReasons, "tags mismatch")
	})
}
