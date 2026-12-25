package script

import (
	"errors"
	"maps"
	"strings"

	funcs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

// Parse retains the original runtimev2 API.
func Parse(name, script string, fn map[string]*runtimev2.Fn) (*runtimev2.Script, error) {
	s, err := engine.ParseV2(name, script, fn)
	if err == nil && strings.Contains(script, "dql") {
		funcs.PlanCalls(s.Stmts, fn, nil)
	}
	return s, err
}

// Options selects the backend and syntax independently. The zero value
// runs legacy syntax on the register VM.
type Options struct {
	Legacy      bool
	LanguageABI parser.LanguageABI
}

// Script owns exactly one immutable compiled representation.
type Script struct {
	Program     *vm.Program
	Legacy      *runtimev2.Script
	assignments map[int]token.LnColPos
}

func Compile(name, source string, fns map[string]*runtimev2.Fn, opts Options) (*Script, error) {
	if opts.Legacy {
		if opts.LanguageABI >= parser.LanguageABIWave1 {
			return nil, errors.New("Wave 1 syntax requires the register VM")
		}
		s, err := Parse(name, source, maps.Clone(fns))
		if err != nil {
			return nil, err
		}
		return &Script{Legacy: s}, nil
	}
	var stmts ast.Stmts
	var minABI parser.LanguageABI
	if opts.LanguageABI >= parser.LanguageABIWave1 {
		result := parser.ParsePipelineWithOptions(name, source, parser.ParseOptions{LanguageABI: opts.LanguageABI})
		if len(result.Errors) > 0 {
			return nil, result.Errors[0]
		}
		stmts, minABI = result.Stmts, result.MinLanguageABI
	} else {
		var err error
		stmts, err = parser.ParsePipeline(name, source)
		if err != nil {
			return nil, err
		}
	}
	if fns == nil {
		fns = map[string]*runtimev2.Fn{}
	}
	registry := funcs.BuildArbiterVMRegistry(fns)
	stmts, assignments := funcs.PlanCalls(stmts, fns, registry)
	prog, err := vm.CompileAST(name, stmts, vm.CompileOptions{Profile: vm.ProfileArbiterV2, Registry: registry, LanguageABI: opts.LanguageABI})
	if err != nil {
		// Recover the complete legacy parent position chain on invalid
		// standard calls. Never replay a custom checker or execute a script.
		if opts.LanguageABI < parser.LanguageABIWave1 && registry == funcs.BuildArbiterVMRegistry(nil) {
			if _, checkErr := Parse(name, source, fns); checkErr != nil {
				return nil, checkErr
			}
		}
		return nil, err
	}
	prog.MinLanguageABI = max(prog.MinLanguageABI, int(minABI))
	return &Script{Program: prog, assignments: assignments}, nil
}

// Run borrows the caller's private data and cancellation signal for this execution.
func (s *Script) Run(signal runtimev2.Signal, private map[runtimev2.TaskP]any) error {
	if s.Legacy != nil {
		if err := s.Legacy.Run(signal, runtimev2.WithPrivate(private)); err != nil {
			return err
		}
		return nil
	}
	err := vm.Run(s.Program, vm.ExecOptions{SignalV2: signal, PrivateV2: private})
	if e, ok := err.(*errchain.PlError); ok && len(e.PosChain) == 1 {
		op, assigned := s.assignments[e.PosChain[0].Pos]
		switch e.Err {
		case "the number of left and right operands is not equal":
			if assigned {
				return errchain.NewErr(s.Program.Name, op, e.Err)
			}
		case "multiple return values":
			if !assigned {
				diagnostic := e.Copy()
				diagnostic.Err = "there are multiple return values"
				return diagnostic
			}
		}
	}
	return err
}
