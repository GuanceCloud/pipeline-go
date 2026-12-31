package arbiter

import (
	"context"
	"fmt"
	"io"

	funcs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/dql"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/logging"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/opt"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/request"
	sc "github.com/GuanceCloud/pipeline-go/pkg/arbiter/script"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/session"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/trigger"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/parser"
)

const (
	defaultSandboxFuel         int64 = 10_000_000
	defaultSandboxMaxCallDepth int   = 64
	defaultSandboxMaxMemBytes  int64 = 64 << 20
)

// ErrCancelled is returned when execution is aborted by an external cancellation
// signal with WithErrorOnSignal(true) enabled (distinct from script exit()).
var ErrCancelled = sc.ErrCancelled

type Config struct {
	Fn           map[string]*runtimev2.Fn
	Private      map[runtimev2.TaskP]any
	Signal       runtimev2.Signal
	ProgramCache *ProgramCache
	engine       sc.Options

	fnExplicit       bool
	profile          execctx.ExecutionProfile
	hasProfile       bool
	fuel             int64
	maxCallDepth     int
	maxMemoryBytes   int64
	errorOnSignal    bool
	errorOnSignalSet bool
}

type Opt func(*Config)

func WithProgramCache(cache *ProgramCache) Opt {
	return func(c *Config) {
		c.ProgramCache = cache
	}
}

// WithFuncs replaces the builtin allowlist. Explicit nil or empty maps
// disable all registered functions.
func WithFuncs(fn map[string]*runtimev2.Fn) Opt {
	if fn == nil {
		fn = map[string]*runtimev2.Fn{}
	}
	return func(c *Config) {
		c.Fn = fn
		c.fnExplicit = true
	}
}

func WithDQLKodo(url, wsUUID string, timeRange []int64) Opt {
	return func(c *Config) {
		dql := dql.NewDQLKodo(url, wsUUID, timeRange)
		c.Private[funcs.PDQLCli] = dql
	}
}

func WithDQLOpenAPI(endpoint string, apikey string, timeRange []int64) Opt {
	return func(c *Config) {
		dqlCli := dql.NewDQLOpenAPI(
			endpoint, dql.OpenAPIPath, apikey, timeRange)
		c.Private[funcs.PDQLCli] = dqlCli
	}
}

func WithDQLClient(cli dql.DQL) Opt {
	return func(c *Config) {
		c.Private[funcs.PDQLCli] = cli
	}
}

func WithStdout(writer io.Writer) Opt {
	return func(c *Config) {
		c.Private[funcs.PStdout] = writer
	}
}

func WithOptions(options *opt.Option) Opt {
	return func(c *Config) {
		c.Private[funcs.POptions] = options
	}
}

func WithTrigger(tr *trigger.Trigger) Opt {
	return func(c *Config) {
		c.Private[funcs.PTrigger] = tr
	}
}

func WithHTTPClient(client *request.HTTPClient) Opt {
	return func(c *Config) {
		c.Private[funcs.PHTTPClient] = client
	}
}

func WithLogWriter(writer logging.Writer) Opt {
	return func(c *Config) {
		c.Private[funcs.PLogWriter] = writer
	}
}

func WithExecContext(ec *execctx.Context) Opt {
	return func(c *Config) {
		if ec == nil {
			return
		}
		if c.Private == nil {
			c.Private = map[runtimev2.TaskP]any{}
		}
		c.Private[funcs.PExecContext] = ec
		if ec.Clock != nil {
			if _, exists := c.Private[funcs.PClock]; !exists {
				c.Private[funcs.PClock] = ec.Clock
			}
		}
	}
}

func WithSession(s *session.DecisionSession) Opt {
	return func(c *Config) {
		if s == nil {
			return
		}
		if c.Private == nil {
			c.Private = map[runtimev2.TaskP]any{}
		}
		c.Private[funcs.PSession] = s
		if ec := s.Context(); ec != nil {
			if _, exists := c.Private[funcs.PExecContext]; !exists {
				c.Private[funcs.PExecContext] = ec
			}
			if ec.Clock != nil {
				if _, exists := c.Private[funcs.PClock]; !exists {
					c.Private[funcs.PClock] = ec.Clock
				}
			}
		}
	}
}

func WithClock(clk execctx.Clock) Opt {
	return func(c *Config) {
		if clk == nil {
			return
		}
		if c.Private == nil {
			c.Private = map[runtimev2.TaskP]any{}
		}
		c.Private[funcs.PClock] = clk
	}
}

func WithProfile(p execctx.ExecutionProfile) Opt {
	return func(c *Config) {
		c.profile = p
		c.hasProfile = true
	}
}

// WithContext propagates a per-execution context.Context into stateful and DQL builtins.
func WithContext(ctx context.Context) Opt {
	return func(c *Config) {
		if ctx == nil {
			return
		}
		if c.Private == nil {
			c.Private = map[runtimev2.TaskP]any{}
		}
		c.Private[funcs.PContext] = ctx
	}
}

// WithContractDigest binds compilation and execution to a deterministic contract digest.
func WithContractDigest(digest string) Opt {
	return func(c *Config) {
		c.engine.ContractDigest = digest
	}
}

// WithExecutionBounds sets per-execution VM sandbox bounds (fuel, call depth, memory bytes).
// These are runtime-only options and do not affect ProgramCache keys.
func WithExecutionBounds(fuel int64, maxCallDepth int, maxMemBytes int64) Opt {
	return func(c *Config) {
		c.fuel = fuel
		c.maxCallDepth = maxCallDepth
		c.maxMemoryBytes = maxMemBytes
	}
}

// WithErrorOnSignal configures whether external cancellation returns *errchain.PlError wrapping ErrCancelled.
func WithErrorOnSignal(enable bool) Opt {
	return func(c *Config) {
		c.errorOnSignal = enable
		c.errorOnSignalSet = true
	}
}

// WithEngineLegacy selects the runtimev2 interpreter at compile time.
func WithEngineLegacy() Opt { return func(c *Config) { c.engine.Legacy = true } }

// WithEngineVM selects the default register VM at compile time.
func WithEngineVM() Opt { return func(c *Config) { c.engine.Legacy = false } }

// WithLanguageABI opts into a parser ABI, e.g. parser.LanguageABIWave1.
func WithLanguageABI(abi parser.LanguageABI) Opt {
	return func(c *Config) { c.engine.LanguageABI = abi }
}

func WithWave1() Opt { return WithLanguageABI(parser.LanguageABIWave1) }

func configure(cache *ProgramCache, opts []Opt) (*Config, *session.DecisionSession, error) {
	cfg := &Config{Private: map[runtimev2.TaskP]any{}, ProgramCache: cache, Fn: funcs.Funcs}
	for _, o := range opts {
		if o != nil {
			o(cfg)
		}
	}

	var sess *session.DecisionSession
	if v, ok := cfg.Private[funcs.PSession]; ok && v != nil {
		s, ok := v.(*session.DecisionSession)
		if !ok {
			return cfg, nil, fmt.Errorf("arbiter run: context data %s type is unexpected", funcs.PSession)
		}
		sess = s
	}

	var ec *execctx.Context
	if v, ok := cfg.Private[funcs.PExecContext]; ok && v != nil {
		c, ok := v.(*execctx.Context)
		if !ok {
			return cfg, sess, fmt.Errorf("arbiter run: context data %s type is unexpected", funcs.PExecContext)
		}
		ec = c
	}

	if cfg.hasProfile && !cfg.profile.Valid() {
		return cfg, sess, fmt.Errorf("arbiter run: invalid execution profile %q", cfg.profile)
	}

	var effectiveProfile execctx.ExecutionProfile
	if sess != nil {
		effectiveProfile = sess.Profile()
		if cfg.hasProfile && effectiveProfile != "" && cfg.profile != effectiveProfile {
			return cfg, sess, fmt.Errorf("arbiter run: profile mismatch: WithProfile(%q) != session profile %q", cfg.profile, effectiveProfile)
		}
		if ec != nil && ec.Profile != "" && effectiveProfile != "" && ec.Profile != effectiveProfile {
			return cfg, sess, fmt.Errorf("arbiter run: profile mismatch: exec context profile %q != session profile %q", ec.Profile, effectiveProfile)
		}
	} else if ec != nil && ec.Profile != "" {
		if !ec.Profile.Valid() {
			return cfg, sess, fmt.Errorf("arbiter run: invalid exec context profile %q", ec.Profile)
		}
		if cfg.hasProfile && cfg.profile != ec.Profile {
			return cfg, sess, fmt.Errorf("arbiter run: profile mismatch: WithProfile(%q) != exec context profile %q", cfg.profile, ec.Profile)
		}
		effectiveProfile = ec.Profile
	} else if cfg.hasProfile {
		effectiveProfile = cfg.profile
	}

	if effectiveProfile != "" {
		if !effectiveProfile.Valid() {
			return cfg, sess, fmt.Errorf("arbiter run: invalid execution profile %q", effectiveProfile)
		}
		// ExecutionProfile establishes a strict capability ceiling:
		// WithFuncs may only narrow the allowed set, never re-enable forbidden functions.
		upperBound := funcs.FuncsForProfile(effectiveProfile)
		if !cfg.fnExplicit {
			cfg.Fn = upperBound
		} else {
			narrowed := make(map[string]*runtimev2.Fn, len(cfg.Fn))
			for fnName, fn := range cfg.Fn {
				if _, allowed := upperBound[fnName]; allowed {
					narrowed[fnName] = fn
				}
			}
			cfg.Fn = narrowed
		}
	}

	cfg.engine.Profile = effectiveProfile

	if sess != nil && sess.Contract() != nil {
		sessDigest := sess.Contract().Digest()
		if cfg.engine.ContractDigest != "" && sessDigest != "" && cfg.engine.ContractDigest != sessDigest {
			return cfg, sess, fmt.Errorf("arbiter run: contract digest mismatch")
		}
		if cfg.engine.ContractDigest == "" {
			cfg.engine.ContractDigest = sessDigest
		}
	}
	if cfg.engine.ContractDigest != "" {
		cfg.Private[funcs.PContractDigest] = cfg.engine.ContractDigest
	}

	if !cfg.engine.Legacy && effectiveProfile != "" && effectiveProfile != execctx.ProfileLegacy {
		if cfg.fuel <= 0 {
			cfg.fuel = defaultSandboxFuel
		}
		if cfg.maxCallDepth <= 0 {
			cfg.maxCallDepth = defaultSandboxMaxCallDepth
		}
		if cfg.maxMemoryBytes <= 0 {
			cfg.maxMemoryBytes = defaultSandboxMaxMemBytes
		}
		if !cfg.errorOnSignalSet {
			cfg.errorOnSignal = true
		}
	}

	return cfg, sess, nil
}

func (c *Config) runOptions() sc.RunOptions {
	return sc.RunOptions{
		Signal:         c.Signal,
		Private:        c.Private,
		Profile:        c.engine.Profile,
		ContractDigest: c.engine.ContractDigest,
		Fuel:           c.fuel,
		MaxCallDepth:   c.maxCallDepth,
		MaxMemoryBytes: c.maxMemoryBytes,
		ErrorOnSignal:  c.errorOnSignal,
	}
}

func abortSession(sess *session.DecisionSession, reason string) {
	if sess != nil {
		sess.Abort(reason)
		sess.Discard()
	}
}

// CompiledScript is safe for repeated and concurrent execution.
type CompiledScript struct {
	script        *sc.Script
	defaultFuel   int64
	defaultDepth  int
	defaultMem    int64
	defaultErrSig bool
}

// Compile parses and checks an Arbiter script once for repeated execution.
func Compile(name, script string, opt ...Opt) (*CompiledScript, error) {
	cfg, _, err := configure(nil, opt)
	if err != nil {
		return nil, err
	}
	s, err := cfg.ProgramCache.getOrCompile(name, script, cfg.Fn, cfg.engine)
	if err != nil {
		return nil, err
	}
	return &CompiledScript{
		script:        s,
		defaultFuel:   cfg.fuel,
		defaultDepth:  cfg.maxCallDepth,
		defaultMem:    cfg.maxMemoryBytes,
		defaultErrSig: cfg.errorOnSignal,
	}, nil
}

// Run executes a pre-compiled Arbiter script with per-invocation runtime options.
func (cs *CompiledScript) Run(opt ...Opt) error {
	if cs == nil || cs.script == nil {
		return nil
	}
	cfg, sess, err := configure(nil, opt)
	if err != nil {
		abortSession(sess, err.Error())
		return err
	}
	runOpts := cfg.runOptions()
	if runOpts.Fuel <= 0 {
		runOpts.Fuel = cs.defaultFuel
	}
	if runOpts.MaxCallDepth <= 0 {
		runOpts.MaxCallDepth = cs.defaultDepth
	}
	if runOpts.MaxMemoryBytes <= 0 {
		runOpts.MaxMemoryBytes = cs.defaultMem
	}
	if !cfg.errorOnSignalSet && cs.defaultErrSig {
		runOpts.ErrorOnSignal = true
	}
	if err := cs.script.RunWithOptions(runOpts); err != nil {
		abortSession(sess, err.Error())
		return err
	}
	if cfg.Signal != nil && cfg.Signal.ExitSignal() {
		abortSession(sess, "execution cancelled by external exit signal")
	}
	return nil
}

func Run(name, script string, opt ...Opt) error {
	cfg, sess, err := configure(DefaultProgramCache, opt)
	if err != nil {
		abortSession(sess, err.Error())
		return err
	}
	s, err := cfg.ProgramCache.getOrCompile(name, script, cfg.Fn, cfg.engine)
	if err != nil {
		abortSession(sess, err.Error())
		return err
	}
	if err := s.RunWithOptions(cfg.runOptions()); err != nil {
		abortSession(sess, err.Error())
		return err
	}
	if cfg.Signal != nil && cfg.Signal.ExitSignal() {
		abortSession(sess, "execution cancelled by external exit signal")
	}
	return nil
}
