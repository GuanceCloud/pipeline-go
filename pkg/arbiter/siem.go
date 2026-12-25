package arbiter

import (
	"io"

	funcs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/dql"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/logging"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/opt"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/request"
	sc "github.com/GuanceCloud/pipeline-go/pkg/arbiter/script"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/trigger"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/parser"
)

type Config struct {
	Fn           map[string]*runtimev2.Fn
	Private      map[runtimev2.TaskP]any
	Signal       runtimev2.Signal
	ProgramCache *ProgramCache
	engine       sc.Options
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

// WithEngineLegacy selects the runtimev2 interpreter at compile time.
func WithEngineLegacy() Opt { return func(c *Config) { c.engine.Legacy = true } }

// WithEngineVM selects the default register VM at compile time.
func WithEngineVM() Opt { return func(c *Config) { c.engine.Legacy = false } }

// WithLanguageABI opts into a parser ABI, e.g. parser.LanguageABIWave1.
func WithLanguageABI(abi parser.LanguageABI) Opt {
	return func(c *Config) { c.engine.LanguageABI = abi }
}

func WithWave1() Opt { return WithLanguageABI(parser.LanguageABIWave1) }

func configure(cache *ProgramCache, opts []Opt) *Config {
	cfg := &Config{Private: map[runtimev2.TaskP]any{}, ProgramCache: cache, Fn: funcs.Funcs}
	for _, o := range opts {
		if o != nil {
			o(cfg)
		}
	}
	return cfg
}

// CompiledScript is safe for repeated and concurrent execution.
type CompiledScript struct{ script *sc.Script }

// Compile parses and checks an Arbiter script once for repeated execution.
func Compile(name, script string, opt ...Opt) (*CompiledScript, error) {
	cfg := configure(nil, opt)
	s, err := cfg.ProgramCache.getOrCompile(name, script, cfg.Fn, cfg.engine)
	if err != nil {
		return nil, err
	}
	return &CompiledScript{script: s}, nil
}

// Run executes a pre-compiled Arbiter script with per-invocation runtime options.
func (cs *CompiledScript) Run(opt ...Opt) error {
	if cs == nil || cs.script == nil {
		return nil
	}
	cfg := configure(nil, opt)
	return cs.script.Run(cfg.Signal, cfg.Private)
}

func Run(name, script string, opt ...Opt) error {
	cfg := configure(DefaultProgramCache, opt)
	s, err := cfg.ProgramCache.getOrCompile(name, script, cfg.Fn, cfg.engine)
	if err != nil {
		return err
	}
	return s.Run(cfg.Signal, cfg.Private)
}
