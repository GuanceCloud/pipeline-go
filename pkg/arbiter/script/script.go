package script

import (
	"github.com/GuanceCloud/platypus/pkg/engine"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
)

func Parse(name, script string, fn map[string]*runtimev2.Fn) (*runtimev2.Script, error) {
	// engine.ParseV2 already performs syntax parsing and s.Check().
	return engine.ParseV2(name, script, fn)
}
