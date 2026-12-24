package arbiter

import (
	"io"

	funcs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/dql"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/logging"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/opt"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/request"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/trigger"
	"github.com/GuanceCloud/platypus/pkg/engine"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
)

type Config struct {
	Fn           map[string]*runtimev2.Fn
	Private      map[runtimev2.TaskP]any
	Signal       runtimev2.Signal
	ProgramCache *ProgramCache
	cacheSet     bool
}

type Opt func(*Config)

func WithProgramCache(cache *ProgramCache) Opt {
	return func(c *Config) {
		c.ProgramCache = cache
		c.cacheSet = true
	}
}

func WithFuncs(fn map[string]*runtimev2.Fn) Opt {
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

// CompiledScript is an immutable, pre-parsed and pre-checked Arbiter program
// safe for repeated and concurrent execution.
type CompiledScript struct {
	script *runtimev2.Script
}

// Compile parses and checks an Arbiter script once for repeated execution.
func Compile(name, script string, opt ...Opt) (*CompiledScript, error) {
	cfg := &Config{
		Private: map[runtimev2.TaskP]any{},
	}
	for _, o := range opt {
		if o != nil {
			o(cfg)
		}
	}

	var (
		s   *runtimev2.Script
		err error
	)
	if cfg.cacheSet {
		s, err = cfg.ProgramCache.GetOrCompile(name, script, cfg.Fn)
	} else {
		s, err = engine.ParseV2(name, script, cfg.Fn)
	}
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
	cfg := &Config{
		Private: map[runtimev2.TaskP]any{},
	}
	for _, o := range opt {
		if o != nil {
			o(cfg)
		}
	}
	if err := cs.script.Run(
		cfg.Signal,
		runtimev2.WithPrivate(cfg.Private),
	); err != nil {
		return err
	}
	return nil
}

func Run(name, script string, opt ...Opt) error {
	cfg := &Config{
		Private: map[runtimev2.TaskP]any{},
	}
	for _, o := range opt {
		if o != nil {
			o(cfg)
		}
	}

	cache := DefaultProgramCache
	if cfg.cacheSet {
		cache = cfg.ProgramCache
	}

	s, err := cache.GetOrCompile(name, script, cfg.Fn)
	if err != nil {
		return err
	}

	if err := s.Run(
		cfg.Signal,
		runtimev2.WithPrivate(cfg.Private),
	); err != nil {
		return err
	}
	return nil
}
