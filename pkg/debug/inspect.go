// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

package debug

import (
	"fmt"
	"math"

	arbfuncs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	ptfuncs "github.com/GuanceCloud/pipeline-go/ptinput/funcs"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

// InspectPipeline performs static pre-publish validation on a Pipeline script:
//   - Multi-error RD parser syntax diagnostics (ParsePipelineRDDiagnostics / ParsePipelineWithOptions)
//   - Compile validation against pipeline-go's real 76-builtin Pipeline VM registry
//   - MinLanguageABI, InputKeys, OutputKeys, Effects
//   - Optional unoptimized vs optimized bytecode disassembly and CFG + SSA IR dump
//   - Static Grok NFA audit across every grok() call using manager.CopyDefalutPatterns() + grok.AnalyzePattern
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
	if len(stmts) > 0 {
		report.GrokAudit = AuditScriptGrok(stmts, req.ExtraPatterns)
	}
	if len(parseErrs) > 0 {
		report.Diagnostics = diagnosticsFromPlErrors(parseErrs, "parser")
		return report
	}

	reg := ptfuncs.DefaultPipelineVMRegistry()
	optProg, ssaIR, compErr := compilePipelineForInspect(name, req.Script, req.Scripts, reg, abi, false, includeSSA)
	if compErr != nil {
		report.Diagnostics = []Diagnostic{diagnosticFromError(compErr, "compiler")}
		return report
	}

	report.OK = true
	if optProg.MinLanguageABI > report.MinLanguageABI {
		report.MinLanguageABI = optProg.MinLanguageABI
	}
	report.InputKeys = copySortedStrings(optProg.InputKeys)
	report.OutputKeys = copySortedStrings(optProg.OutputKeys)
	report.Effects = optProg.Effects.String()
	report.InstCountOpt = len(optProg.Code)

	if includeDisasm {
		report.DisasmOpt = optProg.Disassemble()
		noOptProg, _, noOptErr := compilePipelineForInspect(name, req.Script, req.Scripts, reg, abi, true, false)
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
	if len(stmts) > 0 {
		report.GrokAudit = AuditScriptGrok(stmts, req.ExtraPatterns)
	}
	if len(parseErrs) > 0 {
		report.Diagnostics = diagnosticsFromPlErrors(parseErrs, "parser")
		return report
	}

	reg := arbfuncs.BuildArbiterVMRegistry(nil)
	optProg, compErr := compileArbiterProgram(name, req.Script, reg, abi, false, false)
	if compErr != nil {
		report.Diagnostics = []Diagnostic{diagnosticFromError(compErr, "compiler")}
		return report
	}

	report.OK = true
	if optProg.MinLanguageABI > report.MinLanguageABI {
		report.MinLanguageABI = optProg.MinLanguageABI
	}
	report.InputKeys = copySortedStrings(optProg.InputKeys)
	report.OutputKeys = copySortedStrings(optProg.OutputKeys)
	report.Effects = optProg.Effects.String()
	report.InstCountOpt = len(optProg.Code)

	if includeDisasm {
		report.DisasmOpt = optProg.Disassemble()
		noOptProg, noOptErr := compileArbiterProgram(name, req.Script, reg, abi, true, false)
		if noOptErr == nil && noOptProg != nil {
			report.InstCountNoOpt = len(noOptProg.Code)
			report.DisasmNoOpt = noOptProg.Disassemble()
			populateSavings(&report)
		}
	}
	if includeSSA {
		if _, ssaDump, err := vm.CompileSSA(name, req.Script, vm.CompileOptions{
			Profile:     vm.ProfileArbiterV2,
			Registry:    reg,
			LanguageABI: abi,
		}); err == nil && ssaDump != "" {
			report.SSAIR = ssaDump
		} else {
			report.SSAIR = optProg.DisassembleSSA()
		}
	}

	return report
}

func parseWithDiagnostics(name, src string, abi parser.LanguageABI) (ast.Stmts, parser.LanguageABI, []*errchain.PlError) {
	if abi <= parser.LanguageABILegacy {
		stmts, errs := parser.ParsePipelineRDDiagnostics(name, src)
		return stmts, parser.LanguageABILegacy, errs
	}
	res := parser.ParsePipelineWithOptions(name, src, parser.ParseOptions{LanguageABI: abi})
	return res.Stmts, res.MinLanguageABI, res.Errors
}

func compilePipelineForInspect(
	name, src string,
	companions map[string]string,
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
		bundle := make(map[string]string, len(companions)+1)
		for k, v := range companions {
			bundle[k] = v
		}
		bundle[name] = src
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

	if withSSA {
		return vm.CompileSSA(name, src, opts)
	}
	prog, err := vm.CompileSource(name, src, opts)
	return prog, "", err
}

// compileArbiterProgram parses src cleanly into a fresh AST, runs arbfuncs.PlanCalls,
// and compiles it to a Register VM Program (matching pkg/arbiter/script.Compile).
func compileArbiterProgram(
	name, src string,
	reg *vm.FunctionRegistry,
	abi parser.LanguageABI,
	disableOpt bool,
	debugMode bool,
) (*vm.Program, error) {
	stmts, minABI, parseErrs := parseWithDiagnostics(name, src, abi)
	if len(parseErrs) > 0 {
		return nil, parseErrs[0]
	}
	planned, _ := arbfuncs.PlanCalls(stmts, arbfuncs.Funcs, reg)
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
