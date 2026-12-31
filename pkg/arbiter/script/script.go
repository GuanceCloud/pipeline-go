package script

import (
	"errors"
	"fmt"
	"maps"
	"strings"

	funcs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/session"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

const (
	defaultVMMaxStringBytes    = 64 << 20
	defaultVMMaxContainerElems = 1 << 20
	minDerivedContainerElems   = 64
	bytesPerDerivedElem        = 128
)

// ErrCancelled is returned when execution is aborted by an external cancellation
// signal with RunOptions.ErrorOnSignal enabled (distinct from script exit()).
var ErrCancelled = errors.New("arbiter execution cancelled")

// Parse retains the original runtimev2 API.
func Parse(name, script string, fn map[string]*runtimev2.Fn) (*runtimev2.Script, error) {
	s, err := engine.ParseV2(name, script, fn)
	if err == nil && strings.Contains(script, "dql") {
		funcs.PlanCalls(s.Stmts, fn, nil)
	}
	return s, err
}

// Options selects compile-time backend, syntax, profile, and contract binding.
// Runtime execution bounds (Fuel, MaxCallDepth, MaxMemoryBytes, ErrorOnSignal)
// belong strictly to RunOptions so they never pollute ProgramCache keys.
type Options struct {
	Legacy          bool
	LanguageABI     parser.LanguageABI
	Profile         execctx.ExecutionProfile
	ContractDigest  string
	RegistryVersion uint64
}

// RunOptions provides per-execution overrides for Script.RunWithOptions.
type RunOptions struct {
	Signal            runtimev2.Signal
	Private           map[runtimev2.TaskP]any
	Profile           execctx.ExecutionProfile
	ContractDigest    string
	Fuel              int64
	MaxCallDepth      int
	MaxMemoryBytes    int64
	MaxContainerElems int
	ErrorOnSignal     bool
}

// Script owns exactly one immutable compiled representation bound to its
// compile-time profile and contract digest.
type Script struct {
	Program        *vm.Program
	Legacy         *runtimev2.Script
	assignments    map[int]token.LnColPos
	profile        execctx.ExecutionProfile
	contractDigest string
}

// Profile returns the ExecutionProfile this script was compiled for, or "".
func (s *Script) Profile() execctx.ExecutionProfile {
	if s == nil {
		return ""
	}
	return s.profile
}

// ContractDigest returns the contract digest this script was compiled against, or "".
func (s *Script) ContractDigest() string {
	if s == nil {
		return ""
	}
	return s.contractDigest
}

func Compile(name, source string, fns map[string]*runtimev2.Fn, opts Options) (*Script, error) {
	if opts.Profile != "" && !opts.Profile.Valid() {
		return nil, fmt.Errorf("script compile: invalid execution profile %q", opts.Profile)
	}

	if opts.Legacy {
		if opts.LanguageABI >= parser.LanguageABIWave1 {
			return nil, errors.New("Wave 1 syntax requires the register VM")
		}
		if fns == nil && opts.Profile != "" {
			fns = funcs.FuncsForProfile(opts.Profile)
		}
		s, err := Parse(name, source, maps.Clone(fns))
		if err != nil {
			return nil, err
		}
		return &Script{
			Legacy:         s,
			profile:        opts.Profile,
			contractDigest: opts.ContractDigest,
		}, nil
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
	registry := funcs.BuildArbiterVMRegistryWithProfile(fns, opts.Profile)
	stmts, assignments := funcs.PlanCalls(stmts, fns, registry)
	prog, err := vm.CompileAST(name, stmts, vm.CompileOptions{
		Profile:     vm.ProfileArbiterV2,
		Registry:    registry,
		LanguageABI: opts.LanguageABI,
	})
	if err != nil {
		// Recover the complete legacy parent position chain on invalid
		// standard calls. Never replay a custom checker or fall back to runtimev2 execution.
		if opts.LanguageABI < parser.LanguageABIWave1 && opts.Profile == "" && registry == funcs.BuildArbiterVMRegistry(nil) {
			if _, checkErr := Parse(name, source, fns); checkErr != nil {
				return nil, checkErr
			}
		}
		return nil, err
	}
	prog.MinLanguageABI = max(prog.MinLanguageABI, int(minABI))
	return &Script{
		Program:        prog,
		assignments:    assignments,
		profile:        opts.Profile,
		contractDigest: opts.ContractDigest,
	}, nil
}

// Run borrows the caller's private data and cancellation signal for this execution.
func (s *Script) Run(signal runtimev2.Signal, private map[runtimev2.TaskP]any) error {
	return s.RunWithOptions(RunOptions{
		Signal:  signal,
		Private: private,
	})
}

// RunWithOptions executes the compiled script with explicit runtime sandbox and
// profile/contract verification, never falling back silently to runtimev2.
func (s *Script) RunWithOptions(opts RunOptions) error {
	if s == nil {
		return errors.New("script is nil")
	}
	if err := s.validateRuntimeBinding(opts); err != nil {
		return err
	}
	if s.Legacy != nil {
		if err := s.Legacy.Run(opts.Signal, runtimev2.WithPrivate(opts.Private)); err != nil {
			return err
		}
		if opts.ErrorOnSignal && opts.Signal != nil && opts.Signal.ExitSignal() {
			return errchain.NewErrWithCause(s.Legacy.Name, token.LnColPos{}, ErrCancelled)
		}
		return nil
	}
	if s.Program == nil {
		return errors.New("compiled VM program is nil")
	}

	private := opts.Private
	var maxStrBytes int
	maxContainerElems := opts.MaxContainerElems
	if opts.MaxMemoryBytes > 0 {
		if opts.MaxMemoryBytes < defaultVMMaxStringBytes {
			maxStrBytes = int(opts.MaxMemoryBytes)
		} else {
			maxStrBytes = defaultVMMaxStringBytes
		}
		if maxContainerElems <= 0 {
			derived := opts.MaxMemoryBytes / bytesPerDerivedElem
			if derived < minDerivedContainerElems {
				derived = minDerivedContainerElems
			}
			if derived > defaultVMMaxContainerElems {
				derived = defaultVMMaxContainerElems
			}
			maxContainerElems = int(derived)
		}
		cloned := make(map[runtimev2.TaskP]any, len(opts.Private)+1)
		maps.Copy(cloned, opts.Private)
		cloned[funcs.PMemBudget] = funcs.NewMemBudget(opts.MaxMemoryBytes)
		private = cloned
	}

	execOpts := vm.ExecOptions{
		SignalV2:          opts.Signal,
		PrivateV2:         private,
		Fuel:              opts.Fuel,
		MaxCallDepth:      opts.MaxCallDepth,
		MaxStringBytes:    maxStrBytes,
		MaxContainerElems: maxContainerElems,
	}

	v := vm.Acquire()
	defer vm.Release(v)

	err := v.Execute(s.Program, execOpts)
	if err == nil && opts.ErrorOnSignal && v.ExitedBySignal() {
		return errchain.NewErrWithCause(s.Program.Name, token.LnColPos{}, ErrCancelled)
	}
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

func (s *Script) validateRuntimeBinding(opts RunOptions) error {
	var (
		sess *session.DecisionSession
		ec   *execctx.Context
	)
	if opts.Private != nil {
		if v, ok := opts.Private[funcs.PSession]; ok && v != nil {
			parsed, ok := v.(*session.DecisionSession)
			if !ok {
				return fmt.Errorf("script run: context data %s type is unexpected", funcs.PSession)
			}
			sess = parsed
		}
		if v, ok := opts.Private[funcs.PExecContext]; ok && v != nil {
			parsed, ok := v.(*execctx.Context)
			if !ok {
				return fmt.Errorf("script run: context data %s type is unexpected", funcs.PExecContext)
			}
			ec = parsed
		}
	}

	rtProfile := opts.Profile
	if rtProfile != "" && !rtProfile.Valid() {
		return fmt.Errorf("script run: invalid execution profile %q", rtProfile)
	}
	if sess != nil && sess.Profile() != "" {
		if rtProfile != "" && rtProfile != sess.Profile() {
			return fmt.Errorf("script run: profile mismatch: %q != session profile %q", rtProfile, sess.Profile())
		}
		rtProfile = sess.Profile()
	}
	if ec != nil && ec.Profile != "" {
		if rtProfile != "" && rtProfile != ec.Profile {
			return fmt.Errorf("script run: profile mismatch: %q != exec context profile %q", rtProfile, ec.Profile)
		}
		rtProfile = ec.Profile
	}

	isStatefulRuntime := rtProfile != "" && rtProfile != execctx.ProfileLegacy
	if s.profile == "" && isStatefulRuntime {
		return fmt.Errorf("script execution rejected: unprofiled compiled script cannot execute under stateful profile %q", rtProfile)
	}

	if s.profile != "" {
		if rtProfile != "" && rtProfile != s.profile {
			return fmt.Errorf("script execution rejected: compiled for profile %q, runtime profile is %q", s.profile, rtProfile)
		}
		if s.profile != execctx.ProfileLegacy && rtProfile == "" && (sess != nil || ec != nil) {
			return fmt.Errorf("script execution rejected: compiled for profile %q, runtime context has empty profile", s.profile)
		}
	}

	rtDigest := opts.ContractDigest
	if rtDigest == "" && opts.Private != nil {
		if d, ok := opts.Private[funcs.PContractDigest].(string); ok {
			rtDigest = d
		}
	}
	if sess != nil && sess.Contract() != nil {
		sessDigest := sess.Contract().Digest()
		if rtDigest != "" && sessDigest != "" && rtDigest != sessDigest {
			return fmt.Errorf("script execution rejected: runtime contract digest %q != session contract digest %q", rtDigest, sessDigest)
		}
		if rtDigest == "" {
			rtDigest = sessDigest
		}
	}

	if s.contractDigest != "" && rtDigest != s.contractDigest {
		return fmt.Errorf("script execution rejected: compiled for contract %q, runtime contract is %q", s.contractDigest, rtDigest)
	}
	if s.contractDigest == "" && rtDigest != "" {
		return fmt.Errorf("script execution rejected: compiled without contract binding, runtime contract is %q", rtDigest)
	}
	return nil
}
