// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

// Package oracle provides a typed, multi-backend differential verification
// harness for comparing Legacy AST, Register Bytecode VM, and Native JIT
// execution results across Pipeline and Arbiter corpora.
package oracle

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/lang"
	"github.com/GuanceCloud/pipeline-go/lang/platypus"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter"
	arbfuncs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/trigger"
	"github.com/GuanceCloud/pipeline-go/ptinput"
)

// TypedValue preserves exact Go/Point runtime types (avoiding lossy JSON comparison).
type TypedValue struct {
	Kind  string                `json:"kind"` // nil|bool|int64|uint64|float64|string|bytes|list|map
	Bool  bool                  `json:"bool,omitempty"`
	Int   int64                 `json:"int,omitempty"`
	Uint  uint64                `json:"uint,omitempty"`
	Float float64               `json:"float,omitempty"`
	Str   string                `json:"str,omitempty"`
	Bytes []byte                `json:"bytes,omitempty"`
	List  []TypedValue          `json:"list,omitempty"`
	Map   map[string]TypedValue `json:"map,omitempty"`
}

func EncodeTypedValue(v any) TypedValue {
	if v == nil {
		return TypedValue{Kind: "nil"}
	}
	switch x := v.(type) {
	case bool:
		return TypedValue{Kind: "bool", Bool: x}
	case int:
		return TypedValue{Kind: "int64", Int: int64(x)}
	case int64:
		return TypedValue{Kind: "int64", Int: x}
	case uint64:
		return TypedValue{Kind: "uint64", Uint: x}
	case float64:
		return TypedValue{Kind: "float64", Float: x}
	case string:
		return TypedValue{Kind: "string", Str: x}
	case []byte:
		cp := make([]byte, len(x))
		copy(cp, x)
		return TypedValue{Kind: "bytes", Bytes: cp}
	case []any:
		out := make([]TypedValue, len(x))
		for i := range x {
			out[i] = EncodeTypedValue(x[i])
		}
		return TypedValue{Kind: "list", List: out}
	case map[string]any:
		out := make(map[string]TypedValue, len(x))
		for k, elem := range x {
			out[k] = EncodeTypedValue(elem)
		}
		return TypedValue{Kind: "map", Map: out}
	default:
		return TypedValue{Kind: fmt.Sprintf("%T", v), Str: fmt.Sprintf("%v", v)}
	}
}

func (a TypedValue) Equal(b TypedValue) bool {
	if a.Kind != b.Kind {
		return false
	}
	switch a.Kind {
	case "nil":
		return true
	case "bool":
		return a.Bool == b.Bool
	case "int64":
		return a.Int == b.Int
	case "uint64":
		return a.Uint == b.Uint
	case "float64":
		if math.IsNaN(a.Float) && math.IsNaN(b.Float) {
			return true
		}
		return a.Float == b.Float
	case "string":
		return a.Str == b.Str
	case "bytes":
		return bytes.Equal(a.Bytes, b.Bytes)
	case "list":
		if len(a.List) != len(b.List) {
			return false
		}
		for i := range a.List {
			if !a.List[i].Equal(b.List[i]) {
				return false
			}
		}
		return true
	case "map":
		if len(a.Map) != len(b.Map) {
			return false
		}
		for k, va := range a.Map {
			vb, ok := b.Map[k]
			if !ok || !va.Equal(vb) {
				return false
			}
		}
		return true
	default:
		return a.Str == b.Str
	}
}

type KVEntry struct {
	Key   string     `json:"key"`
	IsTag bool       `json:"is_tag"`
	Value TypedValue `json:"value"`
}

type PipelineCase struct {
	ID          string
	Name        string
	Scripts     map[string]string
	EntryScript string
	Category    point.Category
	Measurement string
	Tags        map[string]string
	Fields      map[string]any
	Time        time.Time
	LogOption   *lang.LogOption
}

type PipelineResult struct {
	Measurement  string           `json:"measurement"`
	Category     string           `json:"category"`
	TimeUnixNano int64            `json:"time_unix_nano"`
	KVs          []KVEntry        `json:"kvs"`
	Dropped      bool             `json:"dropped"`
	SubPoints    []PipelineResult `json:"sub_points,omitempty"`
	CompileErr   string           `json:"compile_err,omitempty"`
	RuntimeErr   string           `json:"runtime_err,omitempty"`
}

type ArbiterCase struct {
	ID     string
	Name   string
	Script string
}

type ArbiterResult struct {
	Stdout       string `json:"stdout,omitempty"`
	TriggerCount int    `json:"trigger_count"`
	LogCount     int    `json:"log_count"`
	CompileErr   string `json:"compile_err,omitempty"`
	RuntimeErr   string `json:"runtime_err,omitempty"`
}

type Diff struct {
	Field string `json:"field"`
	Want  string `json:"want"`
	Got   string `json:"got"`
}

// ComparePipelineResults performs strict typed comparison of two Pipeline outputs.
func ComparePipelineResults(want, got PipelineResult) []Diff {
	var diffs []Diff
	add := func(field, w, g string) {
		diffs = append(diffs, Diff{Field: field, Want: w, Got: g})
	}

	if (want.CompileErr != "") != (got.CompileErr != "") {
		add("compile_err", want.CompileErr, got.CompileErr)
		return diffs
	}
	if want.CompileErr != "" {
		return diffs
	}
	if (want.RuntimeErr != "") != (got.RuntimeErr != "") {
		add("runtime_err", want.RuntimeErr, got.RuntimeErr)
	}
	if want.Measurement != got.Measurement {
		add("measurement", want.Measurement, got.Measurement)
	}
	if want.Category != got.Category {
		add("category", want.Category, got.Category)
	}
	if want.TimeUnixNano != got.TimeUnixNano {
		add("time", fmt.Sprintf("%d", want.TimeUnixNano), fmt.Sprintf("%d", got.TimeUnixNano))
	}
	if want.Dropped != got.Dropped {
		add("dropped", fmt.Sprintf("%v", want.Dropped), fmt.Sprintf("%v", got.Dropped))
	}

	wMap := kvSliceToMap(want.KVs)
	gMap := kvSliceToMap(got.KVs)
	seen := make(map[string]struct{}, len(wMap)+len(gMap))
	keys := make([]string, 0, len(wMap)+len(gMap))
	for k := range wMap {
		seen[k] = struct{}{}
		keys = append(keys, k)
	}
	for k := range gMap {
		if _, ok := seen[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	for _, k := range keys {
		we, wok := wMap[k]
		ge, gok := gMap[k]
		if !wok {
			add("kv."+k, "<missing>", fmt.Sprintf("tag=%v %+v", ge.IsTag, ge.Value))
			continue
		}
		if !gok {
			add("kv."+k, fmt.Sprintf("tag=%v %+v", we.IsTag, we.Value), "<missing>")
			continue
		}
		if we.IsTag != ge.IsTag {
			add("kv."+k+".is_tag", fmt.Sprintf("%v", we.IsTag), fmt.Sprintf("%v", ge.IsTag))
		}
		if !we.Value.Equal(ge.Value) {
			add("kv."+k+".value", fmt.Sprintf("%+v", we.Value), fmt.Sprintf("%+v", ge.Value))
		}
	}

	if len(want.SubPoints) != len(got.SubPoints) {
		add("sub_points.len", fmt.Sprintf("%d", len(want.SubPoints)), fmt.Sprintf("%d", len(got.SubPoints)))
	} else {
		for i := range want.SubPoints {
			for _, d := range ComparePipelineResults(want.SubPoints[i], got.SubPoints[i]) {
				add(fmt.Sprintf("sub_points[%d].%s", i, d.Field), d.Want, d.Got)
			}
		}
	}
	return diffs
}

func kvSliceToMap(kvs []KVEntry) map[string]KVEntry {
	m := make(map[string]KVEntry, len(kvs))
	for _, kv := range kvs {
		m[kv.Key] = kv
	}
	return m
}

func CompareArbiterResults(want, got ArbiterResult) []Diff {
	var diffs []Diff
	add := func(field, w, g string) {
		diffs = append(diffs, Diff{Field: field, Want: w, Got: g})
	}
	if (want.CompileErr != "") != (got.CompileErr != "") {
		add("compile_err", want.CompileErr, got.CompileErr)
		return diffs
	}
	if (want.RuntimeErr != "") != (got.RuntimeErr != "") {
		add("runtime_err", want.RuntimeErr, got.RuntimeErr)
	}
	if want.Stdout != got.Stdout {
		add("stdout", want.Stdout, got.Stdout)
	}
	if want.TriggerCount != got.TriggerCount {
		add("trigger_count", fmt.Sprintf("%d", want.TriggerCount), fmt.Sprintf("%d", got.TriggerCount))
	}
	if want.LogCount != got.LogCount {
		add("log_count", fmt.Sprintf("%d", want.LogCount), fmt.Sprintf("%d", got.LogCount))
	}
	return diffs
}

// PipelineBackend executes a PipelineCase under a specific engine backend.
type PipelineBackend interface {
	Name() string
	RunPipeline(ctx context.Context, tc PipelineCase) PipelineResult
}

// ArbiterBackend executes an ArbiterCase under a specific engine backend.
type ArbiterBackend interface {
	Name() string
	RunArbiter(ctx context.Context, tc ArbiterCase) ArbiterResult
}

// LegacyPipelineBackend executes Pipeline scripts using the reference Platypus v1 runtime.
type LegacyPipelineBackend struct{}

func (LegacyPipelineBackend) Name() string { return "legacy-ast-v1" }

func (LegacyPipelineBackend) RunPipeline(_ context.Context, tc PipelineCase) PipelineResult {
	return runPipelineWithBackend(tc, lang.BackendLegacy)
}

// VMPipelineBackend executes Pipeline scripts using the Register Bytecode VM (single-point Run).
type VMPipelineBackend struct{}

func (VMPipelineBackend) Name() string { return "register-vm-v1" }

func (VMPipelineBackend) RunPipeline(_ context.Context, tc PipelineCase) PipelineResult {
	return runPipelineWithBackend(tc, lang.BackendVM)
}

// VMBatchPipelineBackend executes Pipeline scripts using PlScript.RunBatch
// (pooled *vm.VM + pooled *ptinput.PointView).
type VMBatchPipelineBackend struct{}

func (VMBatchPipelineBackend) Name() string { return "register-vm-batch-v1" }

func (VMBatchPipelineBackend) RunPipeline(_ context.Context, tc PipelineCase) PipelineResult {
	cat := tc.Category
	if cat == point.UnknownCategory {
		cat = point.Logging
	}
	scripts := tc.Scripts
	entry := tc.EntryScript
	if entry == "" && len(scripts) == 1 {
		for k := range scripts {
			entry = k
		}
	}
	compiled, errs := platypus.NewScripts(scripts,
		lang.WithCat(cat),
		lang.WithCache(),
		lang.WithBackend(lang.BackendVM),
	)
	if err, bad := errs[entry]; bad && err != nil {
		for _, sc := range compiled {
			sc.Cleanup()
		}
		return PipelineResult{CompileErr: err.Error()}
	}
	defer func() {
		for _, sc := range compiled {
			sc.Cleanup()
		}
	}()
	sc := compiled[entry]
	if sc == nil {
		return PipelineResult{CompileErr: fmt.Sprintf("script %q not compiled", entry)}
	}

	ptTime := tc.Time
	if ptTime.IsZero() {
		ptTime = time.Unix(1700000000, 0).UTC()
	}
	fieldsCopy := make(map[string]any, len(tc.Fields))
	for k, v := range tc.Fields {
		fieldsCopy[k] = v
	}
	tagsCopy := make(map[string]string, len(tc.Tags))
	for k, v := range tc.Tags {
		tagsCopy[k] = v
	}

	plpt := ptinput.NewPlPt(cat, tc.Measurement, tagsCopy, fieldsCopy, ptTime)
	rawPt := plpt.Point()
	batchRes := sc.RunBatch([]*point.Point{rawPt}, nil, tc.LogOption)

	wrapped := ptinput.PtWrap(cat, rawPt)
	wrapped.MarkDrop(batchRes.Dropped > 0)
	for _, sub := range batchRes.SubPlPts {
		wrapped.AppendSubPoint(sub)
	}
	res := extractPipelineResult(wrapped)
	if batchRes.Errors > 0 {
		res.RuntimeErr = "batch runtime error"
	}
	return res
}

func runPipelineWithBackend(tc PipelineCase, backend lang.EngineBackend) PipelineResult {
	cat := tc.Category
	if cat == point.UnknownCategory {
		cat = point.Logging
	}
	scripts := tc.Scripts
	entry := tc.EntryScript
	if entry == "" && len(scripts) == 1 {
		for k := range scripts {
			entry = k
		}
	}
	compiled, errs := platypus.NewScripts(scripts,
		lang.WithCat(cat),
		lang.WithCache(),
		lang.WithBackend(backend),
	)
	if err, bad := errs[entry]; bad && err != nil {
		for _, sc := range compiled {
			sc.Cleanup()
		}
		return PipelineResult{CompileErr: err.Error()}
	}
	defer func() {
		for _, sc := range compiled {
			sc.Cleanup()
		}
	}()
	sc := compiled[entry]
	if sc == nil {
		return PipelineResult{CompileErr: fmt.Sprintf("script %q not compiled", entry)}
	}

	ptTime := tc.Time
	if ptTime.IsZero() {
		ptTime = time.Unix(1700000000, 0).UTC()
	}
	fieldsCopy := make(map[string]any, len(tc.Fields))
	for k, v := range tc.Fields {
		fieldsCopy[k] = v
	}
	tagsCopy := make(map[string]string, len(tc.Tags))
	for k, v := range tc.Tags {
		tagsCopy[k] = v
	}

	plpt := ptinput.NewPlPt(cat, tc.Measurement, tagsCopy, fieldsCopy, ptTime)
	runErr := sc.Run(plpt, nil, tc.LogOption)

	res := extractPipelineResult(plpt)
	if runErr != nil {
		res.RuntimeErr = runErr.Error()
	}
	return res
}

func extractPipelineResult(plpt ptinput.PlInputPt) PipelineResult {
	res := PipelineResult{
		Measurement:  plpt.GetPtName(),
		Category:     plpt.Category().String(),
		TimeUnixNano: plpt.PtTime().UnixNano(),
		Dropped:      plpt.Dropped(),
	}

	if ptWrap, ok := plpt.(*ptinput.Pt); ok && ptWrap.Point() != nil {
		kvs := ptWrap.Point().KVs()
		entries := make([]KVEntry, 0, len(kvs))
		for _, kv := range kvs {
			var raw any
			switch kv.Val.(type) {
			case *point.Field_I:
				raw = kv.GetI()
			case *point.Field_U:
				raw = kv.GetU()
			case *point.Field_F:
				raw = kv.GetF()
			case *point.Field_B:
				raw = kv.GetB()
			case *point.Field_D:
				raw = kv.GetD()
			case *point.Field_S:
				raw = kv.GetS()
			case *point.Field_A:
				v, _, err := ptWrap.GetRaw(kv.Key)
				if err == nil {
					raw = v
				}
			}
			entries = append(entries, KVEntry{
				Key:   kv.Key,
				IsTag: kv.IsTag,
				Value: EncodeTypedValue(raw),
			})
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Key < entries[j].Key })
		res.KVs = entries
	}

	subs := plpt.GetSubPoint()
	if len(subs) > 0 {
		res.SubPoints = make([]PipelineResult, 0, len(subs))
		for _, sp := range subs {
			res.SubPoints = append(res.SubPoints, extractPipelineResult(sp))
		}
	}
	return res
}

type recordingLogWriter struct {
	count int
}

func (w *recordingLogWriter) Push(_ string, _ any) (map[string]any, error) {
	w.count++
	return map[string]any{"ok": true, "accepted": int64(1), "error": ""}, nil
}

// LegacyArbiterBackend executes Arbiter scripts using the reference Platypus v2 runtime.
type LegacyArbiterBackend struct{}

func (LegacyArbiterBackend) Name() string { return "legacy-ast-v2" }

func (LegacyArbiterBackend) RunArbiter(_ context.Context, tc ArbiterCase) ArbiterResult {
	var stdout bytes.Buffer
	tr := &trigger.Trigger{}
	lw := &recordingLogWriter{}

	err := arbiter.Run(tc.Name, tc.Script,
		arbiter.WithFuncs(arbfuncs.Funcs),
		arbiter.WithStdout(&stdout),
		arbiter.WithTrigger(tr),
		arbiter.WithLogWriter(lw),
	)
	res := ArbiterResult{
		Stdout:       stdout.String(),
		TriggerCount: len(tr.Result()),
		LogCount:     lw.count,
	}
	if err != nil {
		res.RuntimeErr = err.Error()
	}
	return res
}

// CaseMismatch captures a differential discrepancy between oracle and candidate backends.
type CaseMismatch struct {
	CaseID    string `json:"case_id"`
	Candidate string `json:"candidate"`
	Diffs     []Diff `json:"diffs"`
}

// Report summarizes a differential corpus run.
type Report struct {
	Oracle     string         `json:"oracle"`
	Candidates []string       `json:"candidates"`
	Total      int            `json:"total"`
	Passed     int            `json:"passed"`
	Failed     int            `json:"failed"`
	Mismatches []CaseMismatch `json:"mismatches,omitempty"`
}

// RunPipelineCorpus executes all cases against oracle and every candidate backend.
func RunPipelineCorpus(ctx context.Context, ref PipelineBackend, candidates []PipelineBackend, cases []PipelineCase) Report {
	rep := Report{
		Oracle:     ref.Name(),
		Candidates: make([]string, 0, len(candidates)),
		Total:      len(cases),
	}
	for _, c := range candidates {
		rep.Candidates = append(rep.Candidates, c.Name())
	}

	for _, tc := range cases {
		want := ref.RunPipeline(ctx, tc)
		caseFailed := false
		for _, cand := range candidates {
			got := cand.RunPipeline(ctx, tc)
			if diffs := ComparePipelineResults(want, got); len(diffs) > 0 {
				caseFailed = true
				rep.Mismatches = append(rep.Mismatches, CaseMismatch{
					CaseID:    tc.ID,
					Candidate: cand.Name(),
					Diffs:     diffs,
				})
			}
		}
		if caseFailed {
			rep.Failed++
		} else {
			rep.Passed++
		}
	}
	return rep
}

// RunArbiterCorpus executes all Arbiter cases against oracle and every candidate backend.
func RunArbiterCorpus(ctx context.Context, ref ArbiterBackend, candidates []ArbiterBackend, cases []ArbiterCase) Report {
	rep := Report{
		Oracle:     ref.Name(),
		Candidates: make([]string, 0, len(candidates)),
		Total:      len(cases),
	}
	for _, c := range candidates {
		rep.Candidates = append(rep.Candidates, c.Name())
	}

	for _, tc := range cases {
		want := ref.RunArbiter(ctx, tc)
		caseFailed := false
		for _, cand := range candidates {
			got := cand.RunArbiter(ctx, tc)
			if diffs := CompareArbiterResults(want, got); len(diffs) > 0 {
				caseFailed = true
				rep.Mismatches = append(rep.Mismatches, CaseMismatch{
					CaseID:    tc.ID,
					Candidate: cand.Name(),
					Diffs:     diffs,
				})
			}
		}
		if caseFailed {
			rep.Failed++
		} else {
			rep.Passed++
		}
	}
	return rep
}
