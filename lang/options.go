package lang

import (
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/ptinput/plcache"
	"github.com/GuanceCloud/pipeline-go/ptinput/plmap"
	"github.com/GuanceCloud/pipeline-go/ptinput/ptwindow"
	plruntime "github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/parser"
)

// EngineBackend selects the execution engine used by compiled Platypus scripts.
type EngineBackend uint8

const (
	// BackendAuto executes scripts on the Register Bytecode VM by default
	// (falling back to Legacy AST only when opaque runtime.Opt closures are passed).
	BackendAuto EngineBackend = iota
	// BackendVM forces compilation and execution on the Register Bytecode VM.
	BackendVM
	// BackendLegacy forces execution on the reference AST interpreter (runtime v1).
	BackendLegacy
	// BackendShadowOracle executes both VM and Legacy AST and tracks any divergence.
	BackendShadowOracle
)

type Opt struct {
	Bucket       func() *plmap.AggBuckets
	BucketShared bool
	PtWindow     func() *ptwindow.WindowPool
	Cache        func() *plcache.Cache

	CustomFnSet bool
	FnCall      map[string]plruntime.FuncCall
	FnCheck     map[string]plruntime.FuncCheck

	Meta map[string]string

	Cat       point.Category
	Namespace string

	Backend     EngineBackend
	LanguageABI parser.LanguageABI

	VMFuel              int64
	VMMaxCallDepth      int
	VMMaxStringBytes    int
	VMMaxContainerElems int
}

type Option func(*Opt)

// WithAggBktUser sets a caller-owned agg bucket shared across scripts.
func WithAggBktUser(bkt *plmap.AggBuckets) Option {
	return func(o *Opt) {
		o.Bucket = func() *plmap.AggBuckets {
			return bkt
		}
		o.BucketShared = true
	}
}

func WithAggBkt(upFn plmap.UploadFunc, globalTags [][2]string) Option {
	return func(o *Opt) {
		o.Bucket = func() *plmap.AggBuckets {
			return plmap.NewAggBkt(upFn, globalTags)
		}
		o.BucketShared = false
	}
}

// WithPtWindow set pt window
func WithPtWindow() Option {
	return func(o *Opt) {
		o.PtWindow = func() *ptwindow.WindowPool {
			return ptwindow.NewManager()
		}
	}
}

// WithCache set cache
func WithCache() Option {
	return func(o *Opt) {
		o.Cache = func() *plcache.Cache {
			cache, _ := plcache.NewCache(time.Second, 100)
			return cache
		}
	}
}

// WithMeta	set meta
func WithMeta(meta map[string]string) Option {
	return func(o *Opt) {
		o.Meta = meta
	}
}

// WithCat set category
func WithCat(cat point.Category) Option {
	return func(o *Opt) {
		o.Cat = cat
	}
}

// WithNS set namespace
func WithNS(ns string) Option {
	return func(o *Opt) {
		o.Namespace = ns
	}
}

// WithFn set functions
func WithFn(call map[string]plruntime.FuncCall,
	check map[string]plruntime.FuncCheck) Option {
	return func(o *Opt) {
		o.CustomFnSet = true
		o.FnCall = call
		o.FnCheck = check
	}
}

// WithBackend selects the Platypus execution backend (BackendAuto, BackendVM,
// BackendLegacy, or BackendShadowOracle).
func WithBackend(b EngineBackend) Option {
	return func(o *Opt) {
		o.Backend = b
	}
}

// WithLanguageABI selects the Platypus parser/compiler language ABI
// (e.g. parser.LanguageABILegacy or parser.LanguageABIWave1).
func WithLanguageABI(abi parser.LanguageABI) Option {
	return func(o *Opt) {
		o.LanguageABI = abi
	}
}

// WithVMFuel configures an optional default per-point VM execution fuel budget
// for both single-point Run and RunBatch (<= 0 means unlimited).
func WithVMFuel(fuel int64) Option {
	return func(o *Opt) {
		o.VMFuel = fuel
	}
}

// WithVMSandboxLimits configures optional VM recursion and memory caps
// (maxCallDepth, maxStringBytes, maxContainerElems; <= 0 uses VM defaults).
func WithVMSandboxLimits(maxCallDepth, maxStringBytes, maxContainerElems int) Option {
	return func(o *Opt) {
		o.VMMaxCallDepth = maxCallDepth
		o.VMMaxStringBytes = maxStringBytes
		o.VMMaxContainerElems = maxContainerElems
	}
}
