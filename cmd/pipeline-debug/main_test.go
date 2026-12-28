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
	"github.com/GuanceCloud/platypus/pkg/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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

func TestCLI_MCPSubcommand(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var stderr bytes.Buffer

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{"mcp"}, inR, outW, &stderr)
		_ = outW.Close()
	}()

	req := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"platypus_list_builtins","arguments":{}}}` + "\n"
	_, err := io.WriteString(inW, req)
	require.NoError(t, err)
	require.NoError(t, inW.Close())

	line, err := bufio.NewReader(outR).ReadBytes('\n')
	require.NoError(t, err)

	var rpcResp mcp.RPCResponse
	require.NoError(t, json.Unmarshal(bytes.TrimSpace(line), &rpcResp))
	require.Nil(t, rpcResp.Error)

	rawRes, _ := json.Marshal(rpcResp.Result)
	var toolRes mcp.ToolCallResult
	require.NoError(t, json.Unmarshal(rawRes, &toolRes))
	require.NotEmpty(t, toolRes.Content)

	var builtins mcp.ListBuiltinsResult
	require.NoError(t, json.Unmarshal([]byte(toolRes.Content[0].Text), &builtins))
	assert.GreaterOrEqual(t, builtins.Count, 120)

	assert.Equal(t, 0, <-done)
	assert.Empty(t, stderr.String())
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
		var builtins mcp.ListBuiltinsResult
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&builtins))
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, 120, builtins.Count)

		cancel()
		assert.Equal(t, 0, <-done)
	})
}
