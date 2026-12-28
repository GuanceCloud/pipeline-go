// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

package debug

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	arbfuncs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	ptfuncs "github.com/GuanceCloud/pipeline-go/ptinput/funcs"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

// InspectPipeline performs static pre-publish validation on a Pipeline script:
//   - Multi-error RD parser syntax diagnostics (ParsePipelineRDDiagnostics / ParsePipelineWithOptions)
//   - Compile validation against pipeline-go's real 76-builtin Pipeline VM registry
//   - MinLanguageABI (propagated across entry script and all referenced use() child scripts)
//   - InputKeys, OutputKeys, Effects
//   - Optional unoptimized vs optimized bytecode disassembly and CFG + SSA IR dump
//   - Static Grok NFA audit across the entry script and companion use() scripts
//     using manager.CopyDefalutPatterns() + grok.AnalyzePattern
func InspectPipeline(req InspectRequest) InspectReport {
	abi := resolveABI(req.LanguageABI, req.Wave1)
	name := scriptNameOrDefault(req.Name)
	includeDisasm := boolOrDefault(req.IncludeDisasm, true)
	includeSSA := boolOrDefault(req.IncludeSSA, true)

	report := InspectReport{
		Profile:        "pipeline",
		LanguageABI:    int(abi),
		MinLanguageABI: int(parser.LanguageABILegacy),
		Effects:        vm.EffectPure.String(),
	}

	stmts, parseMinABI, parseErrs := parseWithDiagnostics(name, req.Script, abi)
	report.MinLanguageABI = int(parseMinABI)
	var grokSafetyDiags []Diagnostic
	if len(stmts) > 0 {
		entries, sDiags := auditScriptGrokWithSafety(name, stmts, req.ExtraPatterns)
		report.GrokAudit = append(report.GrokAudit, entries...)
		grokSafetyDiags = append(grokSafetyDiags, sDiags...)
	}

	// Also statically audit companion scripts (e.g. referenced via use()) for Grok NFA risks.
	if len(req.Scripts) > 0 {
		compNames := make([]string, 0, len(req.Scripts))
		for k := range req.Scripts {
			if k == name {
				continue
			}
			compNames = append(compNames, k)
		}
		sort.Strings(compNames)
		for _, childName := range compNames {
			childStmts, _, _ := parseWithDiagnostics(childName, req.Scripts[childName], abi)
			if len(childStmts) > 0 {
				entries, sDiags := auditScriptGrokWithSafety(childName, childStmts, req.ExtraPatterns)
				report.GrokAudit = append(report.GrokAudit, entries...)
				grokSafetyDiags = append(grokSafetyDiags, sDiags...)
			}
		}
	}

	if len(parseErrs) > 0 {
		report.Diagnostics = diagnosticsFromPlErrors(parseErrs, "parser")
		return report
	}
	if len(grokSafetyDiags) > 0 {
		report.Diagnostics = grokSafetyDiags
		return report
	}

	reg := ptfuncs.DefaultPipelineVMRegistry()
	optProg, ssaIR, compErr := compilePipelineForInspect(name, req.Script, req.Scripts, req.ExtraPatterns, reg, abi, false, includeSSA)
	if compErr != nil {
		report.Diagnostics = []Diagnostic{diagnosticFromError(compErr, "compiler")}
		return report
	}

	report.OK = true
	if progMinABI := maxProgramLanguageABI(optProg); progMinABI > report.MinLanguageABI {
		report.MinLanguageABI = progMinABI
	}
	report.InputKeys = copySortedStrings(optProg.InputKeys)
	report.OutputKeys = copySortedStrings(optProg.OutputKeys)
	report.Effects = optProg.Effects.String()
	report.InstCountOpt = len(optProg.Code)

	if includeDisasm {
		report.DisasmOpt = optProg.Disassemble()
		noOptProg, _, noOptErr := compilePipelineForInspect(name, req.Script, req.Scripts, req.ExtraPatterns, reg, abi, true, false)
		if noOptErr == nil && noOptProg != nil {
			report.InstCountNoOpt = len(noOptProg.Code)
			report.DisasmNoOpt = noOptProg.Disassemble()
			populateSavings(&report)
		}
	}
	if includeSSA {
		if ssaIR == "" {
			ssaIR = optProg.DisassembleSSA()
		}
		report.SSAIR = ssaIR
	}

	return report
}

// InspectArbiter performs static pre-publish validation on an Arbiter script:
//   - Multi-error RD parser syntax diagnostics (ParsePipelineRDDiagnostics / ParsePipelineWithOptions)
//   - Compile validation against pipeline-go's real 44-builtin Arbiter VM registry (with PlanCalls lowering)
//   - MinLanguageABI, InputKeys, OutputKeys, Effects
//   - Optional unoptimized vs optimized bytecode disassembly and CFG + SSA IR dump
//   - Static Grok NFA audit across every grok() call (resolving static extra_patterns + manager.CopyDefalutPatterns())
func InspectArbiter(req InspectRequest) InspectReport {
	abi := resolveABI(req.LanguageABI, req.Wave1)
	name := scriptNameOrDefault(req.Name)
	includeDisasm := boolOrDefault(req.IncludeDisasm, true)
	includeSSA := boolOrDefault(req.IncludeSSA, true)

	report := InspectReport{
		Profile:        "arbiter",
		LanguageABI:    int(abi),
		MinLanguageABI: int(parser.LanguageABILegacy),
		Effects:        vm.EffectPure.String(),
	}

	stmts, parseMinABI, parseErrs := parseWithDiagnostics(name, req.Script, abi)
	report.MinLanguageABI = int(parseMinABI)
	var grokSafetyDiags []Diagnostic
	if len(stmts) > 0 {
		entries, sDiags := auditScriptGrokWithSafety(name, stmts, req.ExtraPatterns)
		report.GrokAudit = entries
		grokSafetyDiags = sDiags
	}
	if len(parseErrs) > 0 {
		report.Diagnostics = diagnosticsFromPlErrors(parseErrs, "parser")
		return report
	}
	if len(grokSafetyDiags) > 0 {
		report.Diagnostics = grokSafetyDiags
		return report
	}

	arbFns := arbiterFuncsWithExtraPatterns(req.ExtraPatterns)
	reg := arbfuncs.BuildArbiterVMRegistry(arbFns)
	optProg, compErr := compileArbiterProgramWithFuncs(name, req.Script, arbFns, reg, abi, false, false)
	if compErr != nil {
		report.Diagnostics = []Diagnostic{diagnosticFromError(compErr, "compiler")}
		return report
	}

	report.OK = true
	if progMinABI := maxProgramLanguageABI(optProg); progMinABI > report.MinLanguageABI {
		report.MinLanguageABI = progMinABI
	}
	report.InputKeys = copySortedStrings(optProg.InputKeys)
	report.OutputKeys = copySortedStrings(optProg.OutputKeys)
	report.Effects = optProg.Effects.String()
	report.InstCountOpt = len(optProg.Code)

	if includeDisasm {
		report.DisasmOpt = optProg.Disassemble()
		noOptProg, noOptErr := compileArbiterProgramWithFuncs(name, req.Script, arbFns, reg, abi, true, false)
		if noOptErr == nil && noOptProg != nil {
			report.InstCountNoOpt = len(noOptProg.Code)
			report.DisasmNoOpt = noOptProg.Disassemble()
			populateSavings(&report)
		}
	}
	if includeSSA {
		if len(req.ExtraPatterns) == 0 {
			if _, ssaDump, err := vm.CompileSSA(name, req.Script, vm.CompileOptions{
				Profile:     vm.ProfileArbiterV2,
				Registry:    reg,
				LanguageABI: abi,
			}); err == nil && ssaDump != "" {
				report.SSAIR = ssaDump
			} else {
				report.SSAIR = optProg.DisassembleSSA()
			}
		} else {
			report.SSAIR = optProg.DisassembleSSA()
		}
	}

	return report
}

// maxProgramLanguageABI returns the highest MinLanguageABI required by prog
// and any transitively referenced child programs in prog.Refs (e.g. via use()).
func maxProgramLanguageABI(prog *vm.Program) int {
	if prog == nil {
		return int(parser.LanguageABILegacy)
	}
	visited := make(map[*vm.Program]struct{}, len(prog.Refs)+1)
	maxABI := prog.MinLanguageABI
	var walk func(p *vm.Program)
	walk = func(p *vm.Program) {
		if p == nil {
			return
		}
		if _, seen := visited[p]; seen {
			return
		}
		visited[p] = struct{}{}
		if p.MinLanguageABI > maxABI {
			maxABI = p.MinLanguageABI
		}
		for _, child := range p.Refs {
			walk(child)
		}
	}
	walk(prog)
	return maxABI
}

func parseWithDiagnostics(name, src string, abi parser.LanguageABI) (ast.Stmts, parser.LanguageABI, []*errchain.PlError) {
	if abi <= parser.LanguageABILegacy {
		stmts, errs := parser.ParsePipelineRDDiagnostics(name, src)
		return stmts, parser.LanguageABILegacy, errs
	}
	res := parser.ParsePipelineWithOptions(name, src, parser.ParseOptions{LanguageABI: abi})
	return res.Stmts, res.MinLanguageABI, res.Errors
}

// buildExtraPatternStmts creates synthetic add_pattern(k, denorm) AST nodes
// ordered cleanly so Pipeline scripts honor InspectRequest.ExtraPatterns /
// PipelineDebugRequest.ExtraPatterns without shifting user source line numbers.
func buildExtraPatternStmts(extraPatterns map[string]string) (ast.Stmts, error) {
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
		return nil, fmt.Errorf("extra_patterns[%q] expanded size (%d bytes) exceeds limit %d bytes", keys[0], oversized[keys[0]], maxAuditExpandedPatternBytes)
	}
	if len(invalid) > 0 {
		keys := make([]string, 0, len(invalid))
		for k := range invalid {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return nil, fmt.Errorf("invalid extra_patterns[%q]: %s", keys[0], invalid[keys[0]])
	}

	keys := make([]string, 0, len(denorm))
	for k := range denorm {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	stmts := make(ast.Stmts, 0, len(keys))
	for _, k := range keys {
		stmts = append(stmts, ast.WrapCallExpr(&ast.CallExpr{
			Name:    "add_pattern",
			NamePos: token.InvalidLnColPos,
			Param: []*ast.Node{
				ast.WrapStringLiteral(&ast.StringLiteral{Val: k}),
				ast.WrapStringLiteral(&ast.StringLiteral{Val: denorm[k].Denormalized()}),
			},
		}))
	}
	return stmts, nil
}

// buildExtraPatternSourcePrefix produces a single-line prefix of add_pattern()
// statements for bundle / legacy compilation paths that accept raw source text.
func buildExtraPatternSourcePrefix(extraPatterns map[string]string) (string, error) {
	if len(extraPatterns) == 0 {
		return "", nil
	}
	denorm, oversized, invalid := denormalizeMapBounded(extraPatterns, realDefaultDenormPatterns())
	if len(oversized) > 0 {
		keys := make([]string, 0, len(oversized))
		for k := range oversized {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return "", fmt.Errorf("extra_patterns[%q] expanded size (%d bytes) exceeds limit %d bytes", keys[0], oversized[keys[0]], maxAuditExpandedPatternBytes)
	}
	if len(invalid) > 0 {
		keys := make([]string, 0, len(invalid))
		for k := range invalid {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return "", fmt.Errorf("invalid extra_patterns[%q]: %s", keys[0], invalid[keys[0]])
	}
	keys := make([]string, 0, len(denorm))
	for k := range denorm {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var sb strings.Builder
	for _, k := range keys {
		sb.WriteString("add_pattern(")
		sb.WriteString(strconv.Quote(k))
		sb.WriteString(", ")
		sb.WriteString(strconv.Quote(denorm[k].Denormalized()))
		sb.WriteString(")\n")
	}
	return sb.String(), nil
}

func compilePipelineForInspect(
	name, src string,
	companions map[string]string,
	extraPatterns map[string]string,
	reg *vm.FunctionRegistry,
	abi parser.LanguageABI,
	disableOpt bool,
	withSSA bool,
) (*vm.Program, string, error) {
	opts := vm.CompileOptions{
		Profile:              vm.ProfilePipelineV1,
		Registry:             reg,
		LanguageABI:          abi,
		DisableOptimizations: disableOpt,
	}
	if len(companions) > 0 {
		prefix, err := buildExtraPatternSourcePrefix(extraPatterns)
		if err != nil {
			return nil, "", err
		}
		bundle := make(map[string]string, len(companions)+1)
		for k, v := range companions {
			bundle[k] = prefix + v
		}
		bundle[name] = prefix + src
		progs, errs := vm.CompileBundle(bundle, opts)
		if err := errs[name]; err != nil {
			return nil, "", err
		}
		prog := progs[name]
		if prog == nil {
			for _, err := range errs {
				if err != nil {
					return nil, "", err
				}
			}
			return nil, "", fmt.Errorf("failed to compile pipeline bundle %q", name)
		}
		var ssaIR string
		if withSSA {
			ssaIR = prog.DisassembleSSA()
		}
		return prog, ssaIR, nil
	}

	if len(extraPatterns) > 0 {
		prefixStmts, err := buildExtraPatternStmts(extraPatterns)
		if err != nil {
			return nil, "", err
		}
		stmts, minABI, parseErrs := parseWithDiagnostics(name, src, abi)
		if len(parseErrs) > 0 {
			return nil, "", parseErrs[0]
		}
		combined := make(ast.Stmts, 0, len(prefixStmts)+len(stmts))
		combined = append(combined, prefixStmts...)
		combined = append(combined, stmts...)
		prog, err := vm.CompileAST(name, combined, opts)
		if err != nil {
			return nil, "", err
		}
		if int(minABI) > prog.MinLanguageABI {
			prog.MinLanguageABI = int(minABI)
		}
		var ssaIR string
		if withSSA {
			ssaIR = prog.DisassembleSSA()
		}
		return prog, ssaIR, nil
	}

	if withSSA {
		return vm.CompileSSA(name, src, opts)
	}
	prog, err := vm.CompileSource(name, src, opts)
	return prog, "", err
}

// compileArbiterProgramWithFuncs parses src cleanly into a fresh AST, runs
// arbfuncs.PlanCalls, and compiles it to a Register VM Program.
func compileArbiterProgramWithFuncs(
	name, src string,
	fns map[string]*runtimev2.Fn,
	reg *vm.FunctionRegistry,
	abi parser.LanguageABI,
	disableOpt bool,
	debugMode bool,
) (*vm.Program, error) {
	stmts, minABI, parseErrs := parseWithDiagnostics(name, src, abi)
	if len(parseErrs) > 0 {
		return nil, parseErrs[0]
	}
	planned, _ := arbfuncs.PlanCalls(stmts, fns, reg)
	prog, err := vm.CompileAST(name, planned, vm.CompileOptions{
		Profile:              vm.ProfileArbiterV2,
		Registry:             reg,
		LanguageABI:          abi,
		DisableOptimizations: disableOpt,
		Debug:                debugMode,
	})
	if err != nil {
		return nil, err
	}
	if int(minABI) > prog.MinLanguageABI {
		prog.MinLanguageABI = int(minABI)
	}
	return prog, nil
}

func populateSavings(r *InspectReport) {
	if r.InstCountNoOpt <= 0 {
		return
	}
	saved := r.InstCountNoOpt - r.InstCountOpt
	r.SavedInsts = saved
	r.SavedPct = math.Round((float64(saved)/float64(r.InstCountNoOpt))*1000) / 10
}
