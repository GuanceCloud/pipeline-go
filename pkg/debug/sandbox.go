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

	"github.com/GuanceCloud/grok"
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

// compileExtraDenormPatterns validates and denormalizes caller-supplied
// ExtraPatterns against pipeline-go's real default Grok dictionary while
// preserving typed capture metadata (:int/:float/:bool) and enforcing the
// 64 KiB expanded-pattern safety cap.
func compileExtraDenormPatterns(extraPatterns map[string]string) (map[string]*grok.GrokPattern, error) {
	if len(extraPatterns) == 0 {
		return nil, nil
	}
	denorm, oversized, invalid := denormalizeMapBounded(extraPatterns, realDefaultDenormPatterns())
	if len(oversized) > 0 {
		keys := make([]string, 0, len(oversized))
		for k := range oversized {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return nil, fmt.Errorf("extra_patterns[%q] expanded size (%d bytes) exceeds audit cap of %d bytes", keys[0], oversized[keys[0]], maxAuditExpandedPatternBytes)
	}
	if len(invalid) > 0 {
		keys := make([]string, 0, len(invalid))
		for k := range invalid {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return nil, fmt.Errorf("invalid extra_patterns[%q]: %s", keys[0], invalid[keys[0]])
	}
	return denorm, nil
}

// vmExtraPatternStorage resolves Grok patterns during Pipeline VM compilation
// with exact precedence: lexical add_pattern() scopes > caller ExtraPatterns >
// runtime global defaults. Because ExtraPatterns sit right above global defaults,
// they preserve typed captures (:int/:float/:bool), never shift user source line
// numbers, and are consistently visible both at top-level and inside fn bodies
// (matching AuditScriptGrok).
type vmExtraPatternStorage struct {
	ctx      *vm.CompileContext
	extra    map[string]*grok.GrokPattern
	defaults map[string]*grok.GrokPattern
}

func (s *vmExtraPatternStorage) GetPattern(name string) (*grok.GrokPattern, bool) {
	if s.ctx != nil {
		if gp, ok := s.ctx.GetCompiledPattern(name); ok && gp != nil {
			return gp, true
		}
	}
	if gp, ok := s.extra[name]; ok && gp != nil {
		return gp, true
	}
	if gp, ok := plruntime.DenormalizedGlobalPatterns[name]; ok && gp != nil {
		return gp, true
	}
	if gp, ok := s.defaults[name]; ok && gp != nil {
		return gp, true
	}
	return nil, false
}

func (s *vmExtraPatternStorage) SetPattern(name string, p *grok.GrokPattern) {
	if s.ctx != nil && p != nil {
		s.ctx.SetCompiledPattern(name, p)
	}
}

// pipelineRegistryWithExtraPatterns returns a Pipeline *vm.FunctionRegistry
// preserving all 76 builtins from baseReg verbatim while layering extraPatterns
// into add_pattern() and grok() compile-time resolution without mutating user
// source lines or stripping typed captures.
func pipelineRegistryWithExtraPatterns(baseReg *vm.FunctionRegistry, extraPatterns map[string]string) (*vm.FunctionRegistry, error) {
	if len(extraPatterns) == 0 {
		return baseReg, nil
	}
	extraDenorm, err := compileExtraDenormPatterns(extraPatterns)
	if err != nil {
		return nil, err
	}
	defaults := realDefaultDenormPatterns()

	names := make([]string, 0, len(ptfuncs.FuncsMap))
	for name := range ptfuncs.FuncsMap {
		names = append(names, name)
	}
	sort.Strings(names)

	b := vm.NewRegistryBuilder()
	for _, name := range names {
		spec, ok := baseReg.Lookup(name)
		if !ok || spec == nil {
			continue
		}
		switch name {
		case "add_pattern":
			origSpec := spec
			wrapped := *spec
			wrapped.Check = func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
				if len(expr.Param) != 2 ||
					expr.Param[0] == nil || expr.Param[0].NodeType != ast.TypeStringLiteral ||
					expr.Param[1] == nil || expr.Param[1].NodeType != ast.TypeStringLiteral {
					if origSpec.Check != nil {
						return origSpec.Check(ctx, expr)
					}
					return nil, nil
				}
				patName := expr.Param[0].StringLiteral().Val
				patVal := expr.Param[1].StringLiteral().Val
				storage := &vmExtraPatternStorage{ctx: ctx, extra: extraDenorm, defaults: defaults}
				deP, derr := grok.DenormalizePattern(patVal, storage)
				if derr != nil {
					return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos, derr.Error())
				}
				ctx.SetCompiledPattern(patName, deP)
				return nil, nil
			}
			b.MustRegister(&wrapped)

		case "grok":
			origSpec := spec
			wrapped := *spec
			wrapped.Check = func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
				if expr.Grok == nil &&
					(len(expr.Param) == 2 || len(expr.Param) == 3) &&
					expr.Param[1] != nil && expr.Param[1].NodeType == ast.TypeStringLiteral {
					storage := &vmExtraPatternStorage{ctx: ctx, extra: extraDenorm, defaults: defaults}
					gRe, gErr := grok.CompilePattern(expr.Param[1].StringLiteral().Val, storage)
					if gErr != nil {
						return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos, gErr.Error())
					}
					expr.Grok = gRe
				}
				if origSpec.Check != nil {
					return origSpec.Check(ctx, expr)
				}
				return nil, nil
			}
			b.MustRegister(&wrapped)

		default:
			b.MustRegister(spec)
		}
	}
	return b.Build(), nil
}

// legacyExtraPatternStorage layers caller ExtraPatterns between script-scoped
// add_pattern() definitions and plruntime.DenormalizedGlobalPatterns during
// Legacy Pipeline AST parsing/checking without prepending source lines.
type legacyExtraPatternStorage struct {
	task     *plruntime.Task
	extra    map[string]*grok.GrokPattern
	defaults map[string]*grok.GrokPattern
}

func (s *legacyExtraPatternStorage) GetPattern(name string) (*grok.GrokPattern, bool) {
	if s.task != nil {
		if gp, ok := s.task.GetPattern(name); ok && gp != nil {
			// If gp does not match the global default pointer, it came from a
			// script-scoped add_pattern() call and takes highest precedence.
			if globalDefault := plruntime.DenormalizedGlobalPatterns[name]; gp != globalDefault {
				return gp, true
			}
		}
	}
	if gp, ok := s.extra[name]; ok && gp != nil {
		return gp, true
	}
	if gp, ok := plruntime.DenormalizedGlobalPatterns[name]; ok && gp != nil {
		return gp, true
	}
	if gp, ok := s.defaults[name]; ok && gp != nil {
		return gp, true
	}
	return nil, false
}

func (s *legacyExtraPatternStorage) SetPattern(name string, p *grok.GrokPattern) {
	if s.task != nil && p != nil {
		s.task.SetPattern(name, p)
	}
}

// pipelineLegacyCheckWithExtraPatterns wraps Legacy Pipeline FuncsCheckMap so
// add_pattern() and grok() resolve extraPatterns cleanly without shifting lines
// or stripping typed captures.
func pipelineLegacyCheckWithExtraPatterns(extraPatterns map[string]string) (map[string]plruntime.FuncCheck, error) {
	if len(extraPatterns) == 0 {
		return ptfuncs.FuncsCheckMap, nil
	}
	extraDenorm, err := compileExtraDenormPatterns(extraPatterns)
	if err != nil {
		return nil, err
	}
	defaults := realDefaultDenormPatterns()

	checkMap := make(map[string]plruntime.FuncCheck, len(ptfuncs.FuncsCheckMap))
	for k, fn := range ptfuncs.FuncsCheckMap {
		checkMap[k] = fn
	}

	origAddPat := ptfuncs.FuncsCheckMap["add_pattern"]
	checkMap["add_pattern"] = func(ctx *plruntime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
		if len(funcExpr.Param) != 2 ||
			funcExpr.Param[0] == nil || funcExpr.Param[0].NodeType != ast.TypeStringLiteral ||
			funcExpr.Param[1] == nil || funcExpr.Param[1].NodeType != ast.TypeStringLiteral {
			if origAddPat != nil {
				return origAddPat(ctx, funcExpr)
			}
			return nil
		}
		patName := funcExpr.Param[0].StringLiteral().Val
		patVal := funcExpr.Param[1].StringLiteral().Val
		storage := &legacyExtraPatternStorage{task: ctx, extra: extraDenorm, defaults: defaults}
		deP, derr := grok.DenormalizePattern(patVal, storage)
		if derr != nil {
			return plruntime.NewRunError(ctx, derr.Error(), funcExpr.NamePos)
		}
		ctx.SetPattern(patName, deP)
		return nil
	}

	origGrokCheck := ptfuncs.FuncsCheckMap["grok"]
	checkMap["grok"] = func(ctx *plruntime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
		if funcExpr.Grok == nil &&
			(len(funcExpr.Param) == 2 || len(funcExpr.Param) == 3) &&
			funcExpr.Param[1] != nil && funcExpr.Param[1].NodeType == ast.TypeStringLiteral {
			// Run structural validations matching GrokChecking before compiling.
			if len(funcExpr.Param) == 3 && funcExpr.Param[2].NodeType != ast.TypeBoolLiteral {
				return origGrokCheck(ctx, funcExpr)
			}
			storage := &legacyExtraPatternStorage{task: ctx, extra: extraDenorm, defaults: defaults}
			gRe, gErr := grok.CompilePattern(funcExpr.Param[1].StringLiteral().Val, storage)
			if gErr != nil {
				return plruntime.NewRunError(ctx, gErr.Error(), funcExpr.NamePos)
			}
			funcExpr.Grok = gRe
		}
		if origGrokCheck != nil {
			return origGrokCheck(ctx, funcExpr)
		}
		return nil
	}
	return checkMap, nil
}

// synthFourNonNilGrokParams supplies 4 non-nil placeholder AST nodes so the
// real Arbiter Tier-1 grok fastInvoke unpacks our merged [input, pattern,
// mergedExtraMap, trimSpace] args slice directly.
var synthFourNonNilGrokParams = func() []*ast.Node {
	n := ast.WrapBoolLiteral(&ast.BoolLiteral{Val: true})
	return []*ast.Node{n, n, n, n}
}()

// arbiterRegistryWithExtraPatterns returns an Arbiter *vm.FunctionRegistry
// keeping ALL 44 builtins on Tier-1 Invoke (including grok!) while merging
// extraPatterns underneath any call-site extra_patterns map — supporting Wave 1
// expressions (e.g. grok(nil ?? "abc", ...)), preserving typed captures, and
// leaking zero synthetic locals into ExecutionTrace.
func arbiterRegistryWithExtraPatterns(extraPatterns map[string]string) (*vm.FunctionRegistry, error) {
	baseReg := arbfuncs.BuildArbiterVMRegistry(nil)
	if len(extraPatterns) == 0 {
		return baseReg, nil
	}
	if _, err := compileExtraDenormPatterns(extraPatterns); err != nil {
		return nil, err
	}
	extraCopy := maps.Clone(extraPatterns)

	names := make([]string, 0, len(arbfuncs.Funcs))
	for name := range arbfuncs.Funcs {
		names = append(names, name)
	}
	sort.Strings(names)

	b := vm.NewRegistryBuilder()
	for _, name := range names {
		spec, ok := baseReg.Lookup(name)
		if !ok || spec == nil {
			continue
		}
		if name != "grok" {
			b.MustRegister(spec)
			continue
		}
		origGrok := spec
		wrapped := *spec
		wrapped.Check = func(ctx *vm.CompileContext, e *ast.CallExpr) (any, error) {
			checkTask := runtimev2.GetTask(ctx.ScriptName(), arbfuncs.Funcs)
			plErr := runtimev2.CheckPassParam(checkTask, e, arbfuncs.FnGrokDesc.Params)
			runtimev2.PutTask(checkTask)
			if plErr != nil {
				return nil, plErr
			}
			// Compact ParamNormalized into Param matching arbfuncs/vm_registry.go.
			n := 0
			for _, arg := range e.ParamNormalized {
				if arg != nil {
					e.Param[n] = arg
					n++
				}
			}
			e.Param = e.Param[:n]
			// Leave ConstData nil so Invoke always merges extraCopy with call-site extra_patterns.
			return nil, nil
		}
		wrapped.Invoke = func(v *vm.VM, site *vm.CallSite, args, dst []vm.Value) (int, error) {
			var a [4]vm.Value
			a[2] = vm.MapRefValue(0)
			a[3] = vm.BoolValue(true)
			inIdx := 0
			for i := 0; i < 4; i++ {
				if site.RawExpr == nil || i >= len(site.RawExpr.ParamNormalized) || site.RawExpr.ParamNormalized[i] == nil {
					continue
				}
				if inIdx < len(args) {
					a[i] = args[inIdx]
					inIdx++
				}
			}

			// Merge extraCopy underneath call-site extra_patterns map (if valid map).
			mergedExtraVal := a[2]
			if a[2].Kind == vm.KindMap {
				callLen := 0
				if a[2].Ref != 0 {
					callLen, _ = v.Objects.MapLen(a[2].Ref)
				}
				mergedRef := v.Objects.AllocSmallMap(len(extraCopy) + callLen)
				for k, pat := range extraCopy {
					v.Objects.MapSet(mergedRef, k, vm.StringValue(pat))
				}
				if a[2].Ref != 0 {
					v.Objects.MapRange(a[2].Ref, func(k string, elem vm.Value) bool {
						if elem.Kind == vm.KindString {
							v.Objects.MapSet(mergedRef, k, elem)
						}
						return true
					})
				}
				mergedExtraVal = vm.MapRefValue(mergedRef)
			}

			var rawCopy ast.CallExpr
			if site.RawExpr != nil {
				rawCopy = *site.RawExpr
			}
			rawCopy.ParamNormalized = synthFourNonNilGrokParams

			siteCopy := *site
			siteCopy.ConstData = nil
			siteCopy.RawExpr = &rawCopy

			fullArgs := [4]vm.Value{a[0], a[1], mergedExtraVal, a[3]}
			return origGrok.Invoke(v, &siteCopy, fullArgs[:], dst)
		}
		b.MustRegister(&wrapped)
	}
	return b.Build(), nil
}

// arbiterLegacyFuncsWithExtraPatterns returns a Legacy AST v2 function map
// where grok() merges extraPatterns underneath call-site extra_patterns via a
// synthetic AST MapLiteral (never mutating user task variables).
func arbiterLegacyFuncsWithExtraPatterns(extraPatterns map[string]string) map[string]*runtimev2.Fn {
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
		return runtimev2.CheckPassParam(ctx, expr, arbfuncs.FnGrokDesc.Params)
	}
	wrapped.Call = func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
		callExtra, err := runtimev2.GetParamMap(ctx, expr, arbfuncs.FnGrokDesc.Params, 2)
		if err != nil {
			return err
		}
		merged := make(map[string]string, len(extraCopy)+len(callExtra))
		for k, v := range extraCopy {
			merged[k] = v
		}
		for k, v := range callExtra {
			if s, ok := v.(string); ok {
				merged[k] = s
			}
		}

		keys := make([]string, 0, len(merged))
		for k := range merged {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		kvList := make([][2]*ast.Node, 0, len(keys))
		for _, k := range keys {
			kvList = append(kvList, [2]*ast.Node{
				ast.WrapStringLiteral(&ast.StringLiteral{Val: k}),
				ast.WrapStringLiteral(&ast.StringLiteral{Val: merged[k]}),
			})
		}

		synth := *expr
		synth.PrivateData = nil
		norm := make([]*ast.Node, len(expr.ParamNormalized))
		copy(norm, expr.ParamNormalized)
		if len(norm) > 2 {
			norm[2] = ast.WrapMapLiteral(&ast.MapLiteral{KeyValeList: kvList})
		}
		synth.ParamNormalized = norm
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
