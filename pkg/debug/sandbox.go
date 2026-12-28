// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

package debug

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync"
	"time"

	arbfuncs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	dffunc "github.com/GuanceCloud/pipeline-go/pkg/arbiter/df-func"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/dql"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/logging"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/request"
	ptfuncs "github.com/GuanceCloud/pipeline-go/ptinput/funcs"
	"github.com/GuanceCloud/platypus/pkg/ast"
	plruntime "github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

const (
	errOutboundNetworkBlocked = "http_request blocked in debug sandbox (outbound network disabled)"
	errCallFuncBlocked        = "call_func blocked in debug sandbox (outbound network disabled)"
	maxCapturedStdoutBytes    = 256 << 10 // 256 KiB
	maxCapturedPushLogs       = 256
)

var (
	sandboxPipelineOnce           sync.Once
	sandboxPipelineVMReg          *vm.FunctionRegistry
	sandboxPipelineLegacyCall     map[string]plruntime.FuncCall
	sandboxPipelineLegacyDispatch map[string]plruntime.FuncCall
)

// sandboxedPipelineFuncs returns cached Pipeline VM registry and legacy maps
// where all 75 non-network builtins keep their exact real Tier 1/Tier 2
// implementations while http_request is safely blocked against outbound I/O.
func sandboxedPipelineFuncs() (*vm.FunctionRegistry, map[string]plruntime.FuncCall, map[string]plruntime.FuncCall) {
	sandboxPipelineOnce.Do(func() {
		callMap := make(map[string]plruntime.FuncCall, len(ptfuncs.FuncsMap))
		for k, v := range ptfuncs.FuncsMap {
			callMap[k] = v
		}
		callMap["http_request"] = blockedPipelineHTTPRequest

		sandboxPipelineLegacyCall = callMap
		sandboxPipelineVMReg = ptfuncs.BuildPipelineVMRegistry(callMap, ptfuncs.FuncsCheckMap)
		sandboxPipelineLegacyDispatch = ptfuncs.BuildPipelineLegacyV1Dispatch(sandboxPipelineVMReg, callMap)
	})
	return sandboxPipelineVMReg, sandboxPipelineLegacyCall, sandboxPipelineLegacyDispatch
}

func blockedPipelineHTTPRequest(ctx *plruntime.Task, expr *ast.CallExpr) *errchain.PlError {
	pos := token.InvalidLnColPos
	if expr != nil {
		pos = expr.NamePos
	}
	return plruntime.NewRunError(ctx, errOutboundNetworkBlocked, pos)
}

// arbiterFuncsWithExtraPatterns returns a per-request Arbiter function map where
// grok() merges extraPatterns underneath any call-site extra_patterns argument.
// When extraPatterns is empty, it returns arbfuncs.Funcs directly.
func arbiterFuncsWithExtraPatterns(extraPatterns map[string]string) map[string]*runtimev2.Fn {
	if len(extraPatterns) == 0 {
		return arbfuncs.Funcs
	}
	extraCopy := maps.Clone(extraPatterns)
	fns := make(map[string]*runtimev2.Fn, len(arbfuncs.Funcs))
	for k, fn := range arbfuncs.Funcs {
		fns[k] = fn
	}
	orig := arbfuncs.Funcs["grok"]
	if orig == nil {
		return fns
	}
	wrapped := *orig
	wrapped.CallCheck = func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
		// Validate params without precompiling against defaultPatterns alone,
		// so runtime Call merges extraCopy underneath call-site extra_patterns.
		return runtimev2.CheckPassParam(ctx, expr, arbfuncs.FnGrokDesc.Params)
	}
	wrapped.Call = func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
		callExtra, err := runtimev2.GetParamMap(ctx, expr, arbfuncs.FnGrokDesc.Params, 2)
		if err != nil {
			return err
		}
		merged := make(map[string]any, len(extraCopy)+len(callExtra))
		for k, v := range extraCopy {
			merged[k] = v
		}
		for k, v := range callExtra {
			merged[k] = v
		}

		// Delegate directly to arbfuncs.FnGrok with a shallow CallExpr whose
		// slot 2 points at a synthetic local holding the merged extra_patterns map.
		synth := *expr
		synth.PrivateData = nil
		norm := make([]*ast.Node, len(expr.ParamNormalized))
		copy(norm, expr.ParamNormalized)
		const synthVar = "\x00debug_extra_patterns"
		if len(norm) > 2 {
			norm[2] = ast.WrapIdentifier(&ast.Identifier{Name: synthVar, Start: expr.NamePos})
		}
		synth.ParamNormalized = norm

		ctx.SetVarb(synthVar, runtimev2.V{V: merged, T: ast.Map})
		return arbfuncs.FnGrok(ctx, &synth)
	}
	fns["grok"] = &wrapped
	return fns
}

// MockDQLClient implements dql.DQL in-memory with zero outbound network calls.
// Queries are matched against Mocks by exact query string, then longest matching
// substring, then "*" wildcard fallback, defaulting to an empty 200 response.
type MockDQLClient struct {
	mu        sync.RWMutex
	mocks     map[string]map[string]any
	timeRange []int64
}

// NewMockDQLClient constructs an in-memory DQL client for sandboxed Arbiter debugging.
func NewMockDQLClient(mocks map[string]map[string]any, timeRange []int64) *MockDQLClient {
	cpMocks := make(map[string]map[string]any, len(mocks))
	for k, v := range mocks {
		cpMocks[k] = deepCloneInputMap(v)
	}
	var tr []int64
	if len(timeRange) == 2 {
		tr = []int64{timeRange[0], timeRange[1]}
	}
	return &MockDQLClient{
		mocks:     cpMocks,
		timeRange: tr,
	}
}

func (m *MockDQLClient) TimeRange() []int64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if len(m.timeRange) == 2 {
		return []int64{m.timeRange[0], m.timeRange[1]}
	}
	end := time.Now().UnixMilli()
	start := end - int64(15*time.Minute/time.Millisecond)
	return []int64{start, end}
}

func (m *MockDQLClient) Query(
	_ token.LnColPos,
	q, _ string,
	_, _, _ int64,
	_ []any,
	_, _ bool,
	_ ...string,
) (map[string]any, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if matched, ok := m.lookupMockLocked(q); ok {
		out := deepCloneInputMap(matched)
		if out == nil {
			out = map[string]any{}
		}
		if _, hasSC := out["status_code"]; !hasSC {
			out["status_code"] = int64(200)
		}
		if _, hasSeries := out["series"]; !hasSeries {
			out["series"] = []any{}
		}
		return out, nil
	}

	return map[string]any{
		"status_code": int64(200),
		"series":      []any{},
	}, nil
}

func (m *MockDQLClient) lookupMockLocked(q string) (map[string]any, bool) {
	if len(m.mocks) == 0 {
		return nil, false
	}
	if exact, ok := m.mocks[q]; ok {
		return exact, true
	}
	// Deterministic longest substring match (excluding "*" wildcard).
	keys := make([]string, 0, len(m.mocks))
	for k := range m.mocks {
		if k != "*" && k != "" {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if len(keys[i]) != len(keys[j]) {
			return len(keys[i]) > len(keys[j])
		}
		return keys[i] < keys[j]
	})
	for _, k := range keys {
		if strings.Contains(q, k) {
			return m.mocks[k], true
		}
	}
	if wild, ok := m.mocks["*"]; ok {
		return wild, true
	}
	return nil, false
}

var _ dql.DQL = (*MockDQLClient)(nil)

// recordingLogWriter implements logging.Writer in-memory, optionally forwarding
// to a caller-supplied logging.Writer while capturing bounded, DAG-safe entries.
type recordingLogWriter struct {
	mu        sync.Mutex
	delegate  logging.Writer
	entries   []PushLogEntry
	truncated bool
}

func newRecordingLogWriter(delegate logging.Writer) *recordingLogWriter {
	return &recordingLogWriter{delegate: delegate}
}

func (w *recordingLogWriter) Push(index string, data any) (map[string]any, error) {
	w.mu.Lock()
	if len(w.entries) < maxCapturedPushLogs {
		// Sanitize under total-node & total-byte caps so exponential DAG bombs
		// cannot amplify memory during debug capture.
		sanitized := sanitizeDebugValue(data)
		w.entries = append(w.entries, PushLogEntry{
			Index: index,
			Data:  sanitized,
		})
	} else {
		w.truncated = true
	}
	delegate := w.delegate
	w.mu.Unlock()

	if delegate != nil {
		return delegate.Push(index, data)
	}

	var accepted int64 = 1
	if slice, ok := data.([]any); ok {
		accepted = int64(len(slice))
	}
	return map[string]any{
		"ok":       true,
		"accepted": accepted,
		"error":    "",
	}, nil
}

func (w *recordingLogWriter) Entries() []PushLogEntry {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.entries) == 0 {
		return nil
	}
	out := make([]PushLogEntry, len(w.entries))
	copy(out, w.entries)
	return out
}

func (w *recordingLogWriter) Truncated() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.truncated
}

var _ logging.Writer = (*recordingLogWriter)(nil)

type blockedHTTPClient struct{}

func (blockedHTTPClient) Request(_, _ string, _ map[string]any, _ any) (map[string]any, error) {
	return nil, errors.New(errOutboundNetworkBlocked)
}

var _ request.HTTPCli = blockedHTTPClient{}

type blockedDFCall struct{}

func (blockedDFCall) Call(name string, _ map[string]any) map[string]any {
	return map[string]any{
		"ok":    false,
		"error": fmt.Sprintf("%s (function %q)", errCallFuncBlocked, name),
	}
}

var _ dffunc.DFCall = blockedDFCall{}

type boundedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newBoundedBuffer(limit int) *boundedBuffer {
	if limit <= 0 {
		limit = maxCapturedStdoutBytes
	}
	return &boundedBuffer{limit: limit}
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rem := b.limit - b.buf.Len()
	if rem <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > rem {
		_, _ = b.buf.Write(p[:rem])
		b.truncated = true
		return len(p), nil
	}
	_, _ = b.buf.Write(p)
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	return maps.Clone(in)
}
