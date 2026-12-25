// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

// Package platypus use to parse platypus script
package platypus

import (
	"fmt"
	"strings"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/platypus/pkg/ast"
	plengine "github.com/GuanceCloud/platypus/pkg/engine"
	plruntime "github.com/GuanceCloud/platypus/pkg/engine/runtime"

	"github.com/GuanceCloud/pipeline-go/lang"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/pipeline-go/ptinput/funcs"
	"github.com/GuanceCloud/pipeline-go/ptinput/plcache"
	"github.com/GuanceCloud/pipeline-go/ptinput/plmap"
	"github.com/GuanceCloud/pipeline-go/ptinput/ptwindow"
	"github.com/GuanceCloud/pipeline-go/stats"
)

type Opt struct {
	Meta      map[string]string
	Cat       point.Category
	Namespace string

	Bucket   *plmap.AggBuckets
	PtWindow *ptwindow.WindowPool
	Cache    *plcache.Cache
}

type PlScript struct {
	name    string
	content string
	proc    *plruntime.Script

	opt        Opt
	ownsBucket bool

	metric *stats.BoundMetric

	updateTS int64
}

// NewScripts parse platypus script
func NewScripts(scripts map[string]string, opts ...lang.Option) (
	map[string]*PlScript, map[string]error,
) {
	opt := lang.Opt{}
	for _, o := range opts {
		if o != nil {
			o(&opt)
		}
	}

	switch opt.Cat { //nolint:exhaustive
	case point.MetricDeprecated:
		opt.Cat = point.Metric
	}

	if !opt.CustomFnSet {
		opt.FnCall = funcs.FuncsMap
		opt.FnCheck = funcs.FuncsCheckMap
	}

	ret, retErr := plengine.ParseScript(scripts,
		opt.FnCall, opt.FnCheck)

	retScipt := map[string]*PlScript{}

	for name, ng := range ret {
		tags := map[string]string{
			"category":  opt.Cat.String(),
			"name":      name,
			"namespace": opt.Namespace,

			"lang": "platypus",
		}

		for k, v := range opt.Meta {
			if _, ok := tags[k]; !ok {
				tags[k] = v
			}
		}

		s := &PlScript{
			name:     name,
			content:  scripts[name],
			proc:     ng,
			updateTS: time.Now().UnixNano(),
			metric:   stats.NewBoundMetric(tags),
			opt: Opt{
				Meta:      tags,
				Cat:       opt.Cat,
				Namespace: opt.Namespace,
			},
		}

		if opt.Bucket != nil {
			s.opt.Bucket = opt.Bucket()
			s.ownsBucket = !opt.BucketShared
		}
		if opt.PtWindow != nil {
			s.opt.PtWindow = opt.PtWindow()
		}
		if opt.Cache != nil && scriptUsesCache(ng) {
			s.opt.Cache = opt.Cache()
		}

		retScipt[name] = s
	}

	return retScipt, retErr
}

func (script *PlScript) Engine() *plruntime.Script {
	return script.proc
}

func (script *PlScript) Run(plpt ptinput.PlInputPt, signal plruntime.Signal, opt *lang.LogOption,
) error {
	return script.RunWithRuntimeOpts(plpt, signal, opt)
}

func (script *PlScript) RunWithRuntimeOpts(
	plpt ptinput.PlInputPt,
	signal plruntime.Signal,
	opt *lang.LogOption,
	runtimeOpts ...plruntime.Opt,
) error {
	startTime := time.Now()
	if script.proc == nil {
		return fmt.Errorf("no script")
	}

	if plpt == nil {
		return fmt.Errorf("no data")
	}

	plpt.SetAggBuckets(script.opt.Bucket)
	plpt.SetCache(script.opt.Cache)
	plpt.SetPtWinPool(script.opt.PtWindow)

	err := script.proc.Run(plpt, signal, runtimeOpts...)
	if err != nil {
		script.writeMetric(1, 0, 1, time.Since(startTime))
		return err
	}

	if script.opt.Cat == point.Logging {
		var disable bool
		var ignore []string

		if opt != nil {
			disable = opt.DisableAddStatusField
			ignore = opt.IgnoreStatus
		}

		if plpt.GetStatusMapping() {
			lang.ProcLoggingStatus(plpt, disable, ignore)
		}
	}

	if plpt.Dropped() {
		script.writeMetric(1, 1, 0, time.Since(startTime))
	} else {
		script.writeMetric(1, 0, 0, time.Since(startTime))
	}

	plpt.KeyTime2Time()

	for _, v := range plpt.GetSubPoint() {
		v.KeyTime2Time()
	}

	return nil
}

func (script *PlScript) Name() string {
	return script.name
}

func (script *PlScript) Category() point.Category {
	return script.opt.Cat
}

func (script *PlScript) NS() string {
	return script.opt.Namespace
}

func (script *PlScript) Meta() map[string]string {
	return script.opt.Meta
}

func (script *PlScript) Content() string {
	return script.content
}

// Cleanup is used to clean up resources
func (script *PlScript) Cleanup() {
	if script.opt.Bucket != nil && script.ownsBucket {
		script.opt.Bucket.StopAllBukScanner()
	}
	if script.opt.Cache != nil {
		script.opt.Cache.Stop()
	}
	if script.opt.PtWindow != nil {
		script.opt.PtWindow.Deprecated()
	}
}

func (script *PlScript) writeMetric(pt, ptDrop, ptError float64, cost time.Duration) {
	if script.metric != nil {
		script.metric.Write(pt, ptDrop, ptError, cost)
		return
	}
	stats.WriteMetric(script.opt.Meta, pt, ptDrop, ptError, cost)
}

func scriptUsesCache(sc *plruntime.Script) bool {
	if sc == nil {
		return false
	}
	return scriptUsesCacheVisited(sc, map[*plruntime.Script]struct{}{})
}

func scriptUsesCacheVisited(sc *plruntime.Script, visited map[*plruntime.Script]struct{}) bool {
	if sc == nil {
		return false
	}
	if _, seen := visited[sc]; seen {
		return false
	}
	visited[sc] = struct{}{}

	if stmtsUseCache(sc.Ast) {
		return true
	}
	for _, ref := range sc.CallRef {
		if ref == nil {
			continue
		}
		if child, ok := ref.PrivateData.(*plruntime.Script); ok && scriptUsesCacheVisited(child, visited) {
			return true
		}
	}
	return false
}

func stmtsUseCache(stmts ast.Stmts) bool {
	for _, n := range stmts {
		if nodeUsesCache(n) {
			return true
		}
	}
	return false
}

func nodeUsesCache(n *ast.Node) bool {
	if n == nil {
		return false
	}
	switch n.NodeType { //nolint:exhaustive
	case ast.TypeCallExpr:
		c := n.CallExpr()
		switch strings.ToLower(c.Name) {
		case "cache_get", "cache_set":
			return true
		}
		for _, p := range c.Param {
			if nodeUsesCache(p) {
				return true
			}
		}
		for _, p := range c.ParamNormalized {
			if nodeUsesCache(p) {
				return true
			}
		}
	case ast.TypeListLiteral:
		for _, elem := range n.ListLiteral().List {
			if nodeUsesCache(elem) {
				return true
			}
		}
	case ast.TypeMapLiteral:
		for _, kv := range n.MapLiteral().KeyValeList {
			if nodeUsesCache(kv[0]) || nodeUsesCache(kv[1]) {
				return true
			}
		}
	case ast.TypeInExpr:
		e := n.InExpr()
		return nodeUsesCache(e.LHS) || nodeUsesCache(e.RHS)
	case ast.TypeParenExpr:
		return nodeUsesCache(n.ParenExpr().Param)
	case ast.TypeAttrExpr:
		e := n.AttrExpr()
		return nodeUsesCache(e.Obj) || nodeUsesCache(e.Attr)
	case ast.TypeIndexExpr:
		for _, idx := range n.IndexExpr().Index {
			if nodeUsesCache(idx) {
				return true
			}
		}
	case ast.TypeUnaryExpr:
		return nodeUsesCache(n.UnaryExpr().RHS)
	case ast.TypeArithmeticExpr:
		e := n.ArithmeticExpr()
		return nodeUsesCache(e.LHS) || nodeUsesCache(e.RHS)
	case ast.TypeConditionalExpr:
		e := n.ConditionalExpr()
		return nodeUsesCache(e.LHS) || nodeUsesCache(e.RHS)
	case ast.TypeAssignmentExpr:
		e := n.AssignmentExpr()
		for _, lhs := range e.LHS {
			if nodeUsesCache(lhs) {
				return true
			}
		}
		for _, rhs := range e.RHS {
			if nodeUsesCache(rhs) {
				return true
			}
		}
	case ast.TypeSliceExpr:
		e := n.SliceExpr()
		return nodeUsesCache(e.Obj) || nodeUsesCache(e.Start) || nodeUsesCache(e.End) || nodeUsesCache(e.Step)
	case ast.TypeBlockStmt:
		return stmtsUseCache(n.BlockStmt().Stmts)
	case ast.TypeIfelseStmt:
		e := n.IfelseStmt()
		for _, item := range e.IfList {
			if nodeUsesCache(item.Condition) {
				return true
			}
			if item.Block != nil && stmtsUseCache(item.Block.Stmts) {
				return true
			}
		}
		if e.Else != nil && stmtsUseCache(e.Else.Stmts) {
			return true
		}
	case ast.TypeForStmt:
		e := n.ForStmt()
		if nodeUsesCache(e.Init) || nodeUsesCache(e.Cond) || nodeUsesCache(e.Loop) {
			return true
		}
		if e.Body != nil && stmtsUseCache(e.Body.Stmts) {
			return true
		}
	case ast.TypeForInStmt:
		e := n.ForInStmt()
		if nodeUsesCache(e.Varb) || nodeUsesCache(e.Iter) {
			return true
		}
		if e.Body != nil && stmtsUseCache(e.Body.Stmts) {
			return true
		}
	}
	return false
}
