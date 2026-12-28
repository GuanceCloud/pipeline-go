// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

package debug

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/GuanceCloud/grok"
	"github.com/GuanceCloud/pipeline-go/manager"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/mcp"
)

const maxAuditPatternBytes = 64 << 10 // 64 KiB

var (
	defaultDenormPatternsOnce sync.Once
	defaultDenormPatterns     map[string]*grok.GrokPattern
)

// realDefaultDenormPatterns returns pipeline-go's canonical NFA-slimmed default
// Grok dictionary (sourced from manager.CopyDefalutPatterns()) denormalized once.
func realDefaultDenormPatterns() map[string]*grok.GrokPattern {
	defaultDenormPatternsOnce.Do(func() {
		raw := manager.CopyDefalutPatterns()
		denorm, _ := grok.DenormalizePatternsFromMap(raw)
		if denorm == nil {
			denorm = map[string]*grok.GrokPattern{}
		}
		defaultDenormPatterns = denorm
	})
	return defaultDenormPatterns
}

// layeredPatternStorage resolves Grok patterns across stacked maps from
// innermost (index 0) to outermost (realDefaultDenormPatterns).
type layeredPatternStorage []map[string]*grok.GrokPattern

func (s layeredPatternStorage) GetPattern(name string) (*grok.GrokPattern, bool) {
	for _, layer := range s {
		if layer == nil {
			continue
		}
		if p, ok := layer[name]; ok && p != nil {
			return p, true
		}
	}
	return nil, false
}

func (s layeredPatternStorage) SetPattern(name string, p *grok.GrokPattern) {
	if len(s) > 0 && s[0] != nil && p != nil {
		s[0][name] = p
	}
}

// AnalyzeGrokPattern denormalizes and compiles pattern using pipeline-go's real
// default dictionary (manager.CopyDefalutPatterns()) layered with customPatterns,
// then runs grok.AnalyzePattern for NFA complexity and risk diagnostics.
func AnalyzeGrokPattern(pattern string, customPatterns map[string]string) GrokAuditEntry {
	var layers []map[string]*grok.GrokPattern
	defaults := realDefaultDenormPatterns()
	if len(customPatterns) > 0 {
		customDenorm, invalid := grok.DenormalizePatternsFromMap(customPatterns, defaults)
		if len(invalid) > 0 {
			names := make([]string, 0, len(invalid))
			for k := range invalid {
				names = append(names, k)
			}
			sort.Strings(names)
			return GrokAuditEntry{
				Pattern:      pattern,
				Valid:        false,
				CompileError: fmt.Sprintf("invalid custom pattern %q: %s", names[0], invalid[names[0]]),
				Risk:         grok.RiskHigh.String(),
			}
		}
		layers = append(layers, customDenorm)
	}
	layers = append(layers, defaults)
	return analyzeGrokWithStorage(pattern, layeredPatternStorage(layers))
}

func analyzeGrokWithStorage(pattern string, storage grok.PatternStorageIface) GrokAuditEntry {
	entry := GrokAuditEntry{
		Pattern: pattern,
		Risk:    grok.RiskLow.String(),
	}
	if strings.TrimSpace(pattern) == "" {
		entry.CompileError = "pattern must not be empty"
		entry.Risk = grok.RiskHigh.String()
		return entry
	}
	if len(pattern) > maxAuditPatternBytes {
		entry.CompileError = fmt.Sprintf("pattern length %d exceeds limit %d bytes", len(pattern), maxAuditPatternBytes)
		entry.Risk = grok.RiskCritical.String()
		return entry
	}

	gp, err := grok.DenormalizePattern(pattern, storage)
	if err != nil {
		entry.CompileError = err.Error()
		entry.Risk = grok.RiskHigh.String()
		return entry
	}

	gRe, err := grok.CompilePattern2(gp, storage)
	if err != nil {
		entry.CompileError = err.Error()
		entry.Risk = grok.RiskHigh.String()
		return entry
	}

	expanded := gp.Denormalized()
	stats, err := grok.AnalyzePattern(expanded)
	if err != nil {
		entry.CompileError = err.Error()
		entry.Risk = grok.RiskHigh.String()
		return entry
	}

	entry.Valid = true
	entry.Expanded = expanded
	entry.ExpandedBytes = stats.DenormalizedBytes
	entry.NumInst = stats.NumInst
	entry.NumCaptureGroups = stats.NumCaptureGroups
	entry.NamedCaptures = stats.NamedCaptures
	entry.AnchoredStart = stats.AnchoredStart
	entry.AnchoredEnd = stats.AnchoredEnd
	entry.WildcardCount = stats.WildcardCount
	entry.MaxBitStateInputBytes = stats.MaxBitStateInputBytes
	entry.Risk = stats.Risk.String()
	if len(stats.Warnings) > 0 {
		entry.Warnings = append([]string(nil), stats.Warnings...)
	}
	if len(stats.Suggestions) > 0 {
		entry.Suggestions = append([]string(nil), stats.Suggestions...)
	}
	if names := gRe.MatchNames(); len(names) > 0 {
		entry.MatchNames = append([]string(nil), names...)
	}
	if tv := gp.TypedVar(); len(tv) > 0 {
		entry.TypedVars = make(map[string]string, len(tv))
		for k, v := range tv {
			entry.TypedVars[k] = v
		}
	}
	return entry
}

// AuditScriptGrok statically walks stmts, resolving lexical add_pattern() block
// scopes, call-site Arbiter static extra_patterns maps, optional caller-provided
// extraPatterns, and pipeline-go's real default Grok dictionary
// (manager.CopyDefalutPatterns()), auditing every static grok() call via
// grok.AnalyzePattern.
func AuditScriptGrok(stmts ast.Stmts, extraPatterns map[string]string) []GrokAuditEntry {
	if len(stmts) == 0 {
		return nil
	}
	defaults := realDefaultDenormPatterns()
	baseLayers := []map[string]*grok.GrokPattern{defaults}
	if len(extraPatterns) > 0 {
		if denorm, _ := grok.DenormalizePatternsFromMap(extraPatterns, defaults); len(denorm) > 0 {
			baseLayers = []map[string]*grok.GrokPattern{denorm, defaults}
		}
	}

	w := &grokAuditWalker{
		baseLayers: baseLayers,
		scopes:     []map[string]*grok.GrokPattern{{}},
	}
	w.walkStmts(stmts)
	return w.entries
}

type grokAuditWalker struct {
	baseLayers []map[string]*grok.GrokPattern
	scopes     []map[string]*grok.GrokPattern // outermost at index 0, innermost at end
	entries    []GrokAuditEntry
}

func (w *grokAuditWalker) pushScope() {
	w.scopes = append(w.scopes, map[string]*grok.GrokPattern{})
}

func (w *grokAuditWalker) popScope() {
	if len(w.scopes) > 1 {
		w.scopes = w.scopes[:len(w.scopes)-1]
	}
}

func (w *grokAuditWalker) storageWithExtra(extra map[string]*grok.GrokPattern) layeredPatternStorage {
	layers := make([]map[string]*grok.GrokPattern, 0, 1+len(w.scopes)+len(w.baseLayers))
	if len(extra) > 0 {
		layers = append(layers, extra)
	}
	for i := len(w.scopes) - 1; i >= 0; i-- {
		if len(w.scopes[i]) > 0 {
			layers = append(layers, w.scopes[i])
		}
	}
	layers = append(layers, w.baseLayers...)
	return layeredPatternStorage(layers)
}

func (w *grokAuditWalker) walkStmts(stmts ast.Stmts) {
	for _, st := range stmts {
		w.walkNode(st)
	}
}

func (w *grokAuditWalker) walkBlock(blk *ast.BlockStmt) {
	if blk == nil {
		return
	}
	w.pushScope()
	w.walkStmts(blk.Stmts)
	w.popScope()
}

func (w *grokAuditWalker) walkNode(n *ast.Node) {
	if n == nil {
		return
	}
	switch n.NodeType {
	case ast.TypeBlockStmt:
		w.walkBlock(n.BlockStmt())
	case ast.TypeIfelseStmt:
		ie := n.IfelseStmt()
		for _, elem := range ie.IfList {
			w.walkNode(elem.Condition)
			w.walkBlock(elem.Block)
		}
		if ie.Else != nil {
			w.walkBlock(ie.Else)
		}
	case ast.TypeForStmt:
		fs := n.ForStmt()
		w.pushScope()
		w.walkNode(fs.Init)
		w.walkNode(fs.Cond)
		w.walkNode(fs.Loop)
		if fs.Body != nil {
			w.walkStmts(fs.Body.Stmts)
		}
		w.popScope()
	case ast.TypeForInStmt:
		fi := n.ForInStmt()
		w.walkNode(fi.Iter)
		w.walkBlock(fi.Body)
	case ast.TypeWhileStmt:
		ws := n.WhileStmt()
		w.walkNode(ws.Cond)
		w.walkBlock(ws.Body)
	case ast.TypeFnDecl:
		fn := n.FnDecl()
		for _, p := range fn.Params {
			w.walkNode(p.Default)
		}
		w.walkBlock(fn.Body)
	case ast.TypeReturnStmt:
		for _, v := range n.ReturnStmt().Values {
			w.walkNode(v)
		}
	case ast.TypeAssignmentExpr:
		ae := n.AssignmentExpr()
		for _, l := range ae.LHS {
			w.walkNode(l)
		}
		for _, r := range ae.RHS {
			w.walkNode(r)
		}
	case ast.TypeUnaryExpr:
		w.walkNode(n.UnaryExpr().RHS)
	case ast.TypeArithmeticExpr:
		ae := n.ArithmeticExpr()
		w.walkNode(ae.LHS)
		w.walkNode(ae.RHS)
	case ast.TypeConditionalExpr:
		ce := n.ConditionalExpr()
		w.walkNode(ce.LHS)
		w.walkNode(ce.RHS)
	case ast.TypeInExpr:
		ie := n.InExpr()
		w.walkNode(ie.LHS)
		w.walkNode(ie.RHS)
	case ast.TypeNullCoalesceExpr:
		nc := n.NullCoalesceExpr()
		w.walkNode(nc.LHS)
		w.walkNode(nc.RHS)
	case ast.TypeParenExpr:
		w.walkNode(n.ParenExpr().Param)
	case ast.TypeListLiteral:
		for _, elem := range n.ListLiteral().List {
			w.walkNode(elem)
		}
	case ast.TypeMapLiteral:
		for _, kv := range n.MapLiteral().KeyValeList {
			w.walkNode(kv[0])
			w.walkNode(kv[1])
		}
	case ast.TypeAttrExpr:
		ae := n.AttrExpr()
		w.walkNode(ae.Obj)
		w.walkNode(ae.Attr)
	case ast.TypeIndexExpr:
		ie := n.IndexExpr()
		for _, idx := range ie.Index {
			w.walkNode(idx)
		}
	case ast.TypeSubscriptExpr:
		se := n.SubscriptExpr()
		w.walkNode(se.Obj)
		w.walkNode(se.Index)
	case ast.TypeSliceExpr:
		sl := n.SliceExpr()
		w.walkNode(sl.Obj)
		w.walkNode(sl.Start)
		w.walkNode(sl.End)
		w.walkNode(sl.Step)
	case ast.TypeQualifiedCallExpr:
		for _, arg := range n.QualifiedCallExpr().Param {
			w.walkNode(arg)
		}
	case ast.TypeCallExpr:
		w.handleCallExpr(n.CallExpr())
	}
}

func (w *grokAuditWalker) handleCallExpr(ce *ast.CallExpr) {
	if ce == nil {
		return
	}
	switch strings.ToLower(ce.Name) {
	case "add_pattern":
		if patName, patVal, ok := extractAddPatternArgs(ce); ok {
			// Denormalize immediately against currently visible scopes, matching
			// compile-time add_pattern() snapshot semantics.
			storage := w.storageWithExtra(nil)
			if deP, err := grok.DenormalizePattern(patVal, storage); err == nil && deP != nil {
				w.scopes[len(w.scopes)-1][patName] = deP
			}
		}
	case "grok":
		pat, target, extraRaw := extractGrokCallArgs(ce)
		if pat != "" {
			var extraDenorm map[string]*grok.GrokPattern
			var extraErr string
			if len(extraRaw) > 0 {
				// Layer extra_patterns over current lexical + default scopes.
				mergedBase := w.flattenVisiblePatterns()
				var invalid map[string]string
				extraDenorm, invalid = grok.DenormalizePatternsFromMap(extraRaw, mergedBase)
				if len(invalid) > 0 {
					names := make([]string, 0, len(invalid))
					for k := range invalid {
						names = append(names, k)
					}
					sort.Strings(names)
					extraErr = fmt.Sprintf("invalid extra_patterns entry %q: %s", names[0], invalid[names[0]])
				}
			}
			var entry GrokAuditEntry
			if extraErr != "" {
				entry = GrokAuditEntry{
					Pattern:      pat,
					Valid:        false,
					CompileError: extraErr,
					Risk:         grok.RiskHigh.String(),
				}
			} else {
				entry = analyzeGrokWithStorage(pat, w.storageWithExtra(extraDenorm))
			}
			entry.Line = ce.NamePos.Ln
			entry.Col = ce.NamePos.Col
			entry.Target = target
			w.entries = append(w.entries, entry)
		}
	}
	for _, arg := range ce.Param {
		w.walkNode(arg)
	}
}

func (w *grokAuditWalker) flattenVisiblePatterns() map[string]*grok.GrokPattern {
	merged := make(map[string]*grok.GrokPattern, len(realDefaultDenormPatterns())+8)
	// Outermost to innermost so inner scopes override outer scopes.
	for i := len(w.baseLayers) - 1; i >= 0; i-- {
		for k, v := range w.baseLayers[i] {
			merged[k] = v
		}
	}
	for _, sc := range w.scopes {
		for k, v := range sc {
			merged[k] = v
		}
	}
	return merged
}

func extractAddPatternArgs(ce *ast.CallExpr) (string, string, bool) {
	if len(ce.Param) != 2 || ce.Param[0] == nil || ce.Param[1] == nil {
		return "", "", false
	}
	var nameNode, patNode *ast.Node
	if ce.Param[0].NodeType == ast.TypeStringLiteral && ce.Param[1].NodeType == ast.TypeStringLiteral {
		nameNode, patNode = ce.Param[0], ce.Param[1]
	} else {
		for _, p := range ce.Param {
			if p == nil || p.NodeType != ast.TypeAssignmentExpr {
				continue
			}
			ae := p.AssignmentExpr()
			if len(ae.LHS) != 1 || len(ae.RHS) != 1 || ae.LHS[0] == nil || ae.RHS[0] == nil {
				continue
			}
			if ae.LHS[0].NodeType != ast.TypeIdentifier {
				continue
			}
			switch ae.LHS[0].Identifier().Name {
			case "name":
				nameNode = ae.RHS[0]
			case "pattern":
				patNode = ae.RHS[0]
			}
		}
	}
	if nameNode == nil || patNode == nil ||
		nameNode.NodeType != ast.TypeStringLiteral || patNode.NodeType != ast.TypeStringLiteral {
		return "", "", false
	}
	return nameNode.StringLiteral().Val, patNode.StringLiteral().Val, true
}

func extractGrokCallArgs(ce *ast.CallExpr) (pattern string, target string, extra map[string]string) {
	var extraNode *ast.Node
	positionalIdx := 0
	for _, p := range ce.Param {
		if p == nil {
			positionalIdx++
			continue
		}
		if p.NodeType == ast.TypeAssignmentExpr {
			ae := p.AssignmentExpr()
			if len(ae.LHS) != 1 || len(ae.RHS) != 1 || ae.LHS[0] == nil || ae.RHS[0] == nil {
				continue
			}
			if ae.LHS[0].NodeType != ast.TypeIdentifier {
				continue
			}
			switch ae.LHS[0].Identifier().Name {
			case "input":
				target = ae.RHS[0].String()
			case "pattern":
				if ae.RHS[0].NodeType == ast.TypeStringLiteral {
					pattern = ae.RHS[0].StringLiteral().Val
				}
			case "extra_patterns":
				extraNode = ae.RHS[0]
			}
			continue
		}
		switch positionalIdx {
		case 0:
			target = p.String()
		case 1:
			if p.NodeType == ast.TypeStringLiteral {
				pattern = p.StringLiteral().Val
			}
		case 2:
			if p.NodeType == ast.TypeMapLiteral {
				extraNode = p
			}
		}
		positionalIdx++
	}

	if extraNode != nil && extraNode.NodeType == ast.TypeMapLiteral {
		extra = extractStaticStringMap(extraNode.MapLiteral())
	}
	return pattern, target, extra
}

func extractStaticStringMap(ml *ast.MapLiteral) map[string]string {
	if ml == nil || len(ml.KeyValeList) == 0 {
		return nil
	}
	out := make(map[string]string, len(ml.KeyValeList))
	for _, kv := range ml.KeyValeList {
		if kv[0] == nil || kv[1] == nil || kv[0].NodeType != ast.TypeStringLiteral {
			continue
		}
		k := kv[0].StringLiteral().Val
		if kv[1].NodeType == ast.TypeStringLiteral {
			out[k] = kv[1].StringLiteral().Val
		} else {
			// Mirror runtime map-literal overwrite when a later duplicate key has a non-string value.
			delete(out, k)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func toMCPGrokAnalyses(entries []GrokAuditEntry) []mcp.ScriptGrokAnalysis {
	if len(entries) == 0 {
		return nil
	}
	out := make([]mcp.ScriptGrokAnalysis, 0, len(entries))
	for _, e := range entries {
		out = append(out, mcp.ScriptGrokAnalysis{
			Line:   e.Line,
			Col:    e.Col,
			Target: e.Target,
			Analysis: mcp.GrokAnalysis{
				Valid:                 e.Valid,
				Pattern:               e.Pattern,
				Expanded:              e.Expanded,
				ExpandedBytes:         e.ExpandedBytes,
				NumInst:               e.NumInst,
				AnchoredStart:         e.AnchoredStart,
				WildcardCount:         e.WildcardCount,
				MaxBitStateInputBytes: e.MaxBitStateInputBytes,
				MatchCount:            len(e.MatchNames),
				MatchNames:            e.MatchNames,
				TypedVars:             e.TypedVars,
				Risk:                  e.Risk,
				Warnings:              e.Warnings,
				Suggestions:           e.Suggestions,
				CompileError:          e.CompileError,
			},
		})
	}
	return out
}
