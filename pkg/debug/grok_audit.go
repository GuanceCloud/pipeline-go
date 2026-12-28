// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

package debug

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/GuanceCloud/grok"
	"github.com/GuanceCloud/pipeline-go/manager"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/inspect"
)

const (
	maxAuditPatternBytes         = 64 << 10 // 64 KiB raw pattern cap
	maxAuditExpandedPatternBytes = 64 << 10 // 64 KiB expanded regex cap before CompilePattern2/AnalyzePattern
)

// Match grok.isPatternName syntax: word bytes plus interior '.' or '-' separators.
var grokRefTokenRE = regexp.MustCompile(`%\{([A-Za-z0-9_]+(?:[.-][A-Za-z0-9_]+)*)(?::[^}]*)?\}`)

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

// estimateExpandedBytes computes a fast O(len(raw)) lower-bound estimate of the
// denormalized byte size of raw against storage so exponential pattern bombs
// (e.g. P0..P5 nested 4x per level) are rejected BEFORE grok.DenormalizePattern
// can allocate megabytes.
func estimateExpandedBytes(raw string, storage grok.PatternStorageIface, oversized map[string]int) (est int, oversizedName string, oversizedBytes int) {
	est = len(raw)
	for _, match := range grokRefTokenRE.FindAllStringSubmatch(raw, -1) {
		if len(match) < 2 {
			continue
		}
		refName := match[1]
		if sz, isOver := oversized[refName]; isOver {
			return maxAuditExpandedPatternBytes + 1, refName, sz
		}
		if gp, ok := storage.GetPattern(refName); ok && gp != nil {
			delta := len(gp.Denormalized()) - len(match[0])
			if delta > 0 {
				est += delta
			}
			if est > maxAuditExpandedPatternBytes {
				return est, refName, est
			}
		}
	}
	return est, "", 0
}

// denormalizeMapBounded denormalizes rawMap iteratively against base, stopping
// immediately if any pattern would exceed maxAuditExpandedPatternBytes.
func denormalizeMapBounded(rawMap map[string]string, base map[string]*grok.GrokPattern) (
	denorm map[string]*grok.GrokPattern,
	oversized map[string]int,
	invalid map[string]string,
) {
	denorm = make(map[string]*grok.GrokPattern, len(rawMap))
	oversized = map[string]int{}
	invalid = map[string]string{}
	if len(rawMap) == 0 {
		return denorm, oversized, invalid
	}

	keys := make([]string, 0, len(rawMap))
	for k := range rawMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	remaining := make(map[string]string, len(rawMap))
	for _, k := range keys {
		if len(rawMap[k]) > maxAuditPatternBytes {
			oversized[k] = len(rawMap[k])
			continue
		}
		remaining[k] = rawMap[k]
	}

	// Fixed-point resolution over custom patterns (bounded passes = len(remaining)+1).
	for pass := 0; pass <= len(keys) && len(remaining) > 0; pass++ {
		progressed := false
		remKeys := make([]string, 0, len(remaining))
		for k := range remaining {
			remKeys = append(remKeys, k)
		}
		sort.Strings(remKeys)

		storage := layeredPatternStorage{denorm, base}
		for _, k := range remKeys {
			pat := remaining[k]
			// Check if pat references any unresolved sibling (or itself) in remaining.
			waiting := false
			for _, m := range grokRefTokenRE.FindAllStringSubmatch(pat, -1) {
				if len(m) >= 2 {
					if _, stillPending := remaining[m[1]]; stillPending {
						waiting = true
						break
					}
				}
			}
			if waiting {
				continue
			}

			est, overRef, overSz := estimateExpandedBytes(pat, storage, oversized)
			if overRef != "" || est > maxAuditExpandedPatternBytes {
				if overSz < est {
					overSz = est
				}
				oversized[k] = overSz
				delete(remaining, k)
				progressed = true
				continue
			}

			gp, err := grok.DenormalizePattern(pat, storage)
			if err != nil {
				invalid[k] = err.Error()
				delete(remaining, k)
				progressed = true
				continue
			}
			if len(gp.Denormalized()) > maxAuditExpandedPatternBytes {
				oversized[k] = len(gp.Denormalized())
				delete(remaining, k)
				progressed = true
				continue
			}
			denorm[k] = gp
			delete(remaining, k)
			progressed = true
		}
		if !progressed {
			break
		}
	}

	// Any cyclic or unresolvable remaining definitions are recorded as invalid.
	for k := range remaining {
		invalid[k] = fmt.Sprintf("unable to resolve pattern %q (circular or missing dependency)", k)
	}
	return denorm, oversized, invalid
}

// AnalyzeGrokPattern denormalizes and compiles pattern using pipeline-go's real
// default dictionary (manager.CopyDefalutPatterns()) layered with customPatterns,
// then runs grok.AnalyzePattern for NFA complexity and risk diagnostics.
func AnalyzeGrokPattern(pattern string, customPatterns map[string]string) GrokAuditEntry {
	var layers []map[string]*grok.GrokPattern
	defaults := realDefaultDenormPatterns()
	var customInvalidErr string
	if len(customPatterns) > 0 {
		customDenorm, over, invalid := denormalizeMapBounded(customPatterns, defaults)
		if len(over) > 0 {
			names := make([]string, 0, len(over))
			for k := range over {
				names = append(names, k)
			}
			sort.Strings(names)
			msg := fmt.Sprintf("custom pattern %q expanded size (>= %d bytes) exceeds audit cap of %d bytes", names[0], over[names[0]], maxAuditExpandedPatternBytes)
			return GrokAuditEntry{
				Pattern:       pattern,
				Valid:         false,
				ExpandedBytes: over[names[0]],
				CompileError:  msg,
				Risk:          grok.RiskCritical.String(),
				Warnings:      []string{msg},
				Suggestions:   []string{"eliminate nested pattern amplification (exponential macro expansion) in custom patterns"},
			}
		}
		if len(invalid) > 0 {
			names := make([]string, 0, len(invalid))
			for k := range invalid {
				names = append(names, k)
			}
			sort.Strings(names)
			customInvalidErr = fmt.Sprintf("invalid custom pattern %q: %s", names[0], invalid[names[0]])
		}
		if len(customDenorm) > 0 {
			layers = append(layers, customDenorm)
		}
	}
	layers = append(layers, defaults)
	entry := analyzeGrokWithStorage(pattern, layeredPatternStorage(layers), nil)
	if customInvalidErr != "" {
		if entry.Risk == grok.RiskCritical.String() {
			entry.Warnings = append(entry.Warnings, customInvalidErr)
		} else {
			entry.Valid = false
			entry.CompileError = customInvalidErr
			entry.Risk = grok.RiskHigh.String()
		}
	}
	return entry
}

func analyzeGrokWithStorage(pattern string, storage grok.PatternStorageIface, oversized map[string]int) GrokAuditEntry {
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
		entry.Warnings = []string{entry.CompileError}
		entry.Suggestions = []string{"split or simplify the Grok pattern to stay well below 64 KiB"}
		return entry
	}

	if est, overRef, overSz := estimateExpandedBytes(pattern, storage, oversized); overRef != "" || est > maxAuditExpandedPatternBytes {
		reported := est
		if overSz > reported {
			reported = overSz
		}
		msg := fmt.Sprintf("expanded grok pattern exceeds audit cap of %d bytes (estimated >= %d bytes)", maxAuditExpandedPatternBytes, reported)
		entry.ExpandedBytes = reported
		entry.CompileError = msg
		entry.Risk = grok.RiskCritical.String()
		entry.Warnings = []string{msg}
		entry.Suggestions = []string{"eliminate nested pattern amplification (exponential macro expansion) and keep expanded regexes compact"}
		return entry
	}

	gp, err := grok.DenormalizePattern(pattern, storage)
	if err != nil {
		entry.CompileError = err.Error()
		entry.Risk = grok.RiskHigh.String()
		return entry
	}

	expanded := gp.Denormalized()
	entry.ExpandedBytes = len(expanded)
	if len(expanded) > maxAuditExpandedPatternBytes {
		msg := fmt.Sprintf("expanded grok pattern (%d bytes) exceeds audit cap of %d bytes; skipping regex/NFA compilation", len(expanded), maxAuditExpandedPatternBytes)
		entry.CompileError = msg
		entry.Risk = grok.RiskCritical.String()
		entry.Warnings = []string{msg}
		entry.Suggestions = []string{"eliminate nested pattern amplification or heavy macro duplication to keep expanded regexes below 64 KiB"}
		return entry
	}

	gRe, err := grok.CompilePattern2(gp, storage)
	if err != nil {
		entry.CompileError = err.Error()
		entry.Risk = grok.RiskHigh.String()
		return entry
	}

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
// scopes (resetting scopes inside fn bodies to match VM compiler semantics),
// call-site Arbiter static extra_patterns maps, optional caller-provided
// extraPatterns, and pipeline-go's real default Grok dictionary
// (manager.CopyDefalutPatterns()), auditing every static grok() call via
// grok.AnalyzePattern.
func AuditScriptGrok(stmts ast.Stmts, extraPatterns map[string]string) []GrokAuditEntry {
	return auditScriptGrokNamed("", stmts, extraPatterns)
}

func auditScriptGrokNamed(scriptName string, stmts ast.Stmts, extraPatterns map[string]string) []GrokAuditEntry {
	entries, _ := auditScriptGrokWithSafety(scriptName, stmts, extraPatterns)
	return entries
}

func auditScriptGrokWithSafety(scriptName string, stmts ast.Stmts, extraPatterns map[string]string) ([]GrokAuditEntry, []Diagnostic) {
	if len(stmts) == 0 {
		return nil, nil
	}
	defaults := realDefaultDenormPatterns()
	baseLayers := []map[string]*grok.GrokPattern{defaults}
	baseOversized := map[string]int{}
	var safetyDiags []Diagnostic
	var baseRawExtra map[string]string
	if len(extraPatterns) > 0 {
		baseRawExtra = make(map[string]string, len(extraPatterns))
		for k, v := range extraPatterns {
			baseRawExtra[k] = v
		}
		denorm, over, _ := denormalizeMapBounded(extraPatterns, defaults)
		if len(denorm) > 0 {
			baseLayers = []map[string]*grok.GrokPattern{denorm, defaults}
		}
		if len(over) > 0 {
			keys := make([]string, 0, len(over))
			for k, sz := range over {
				baseOversized[k] = sz
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				safetyDiags = append(safetyDiags, Diagnostic{
					Source:  "grok_audit",
					Message: fmt.Sprintf("extra_patterns[%q] expanded size (%d bytes) exceeds audit cap of %d bytes", k, over[k], maxAuditExpandedPatternBytes),
				})
			}
		}
	}

	w := &grokAuditWalker{
		scriptName:      scriptName,
		defaults:        defaults,
		baseRawExtra:    baseRawExtra,
		baseLayers:      baseLayers,
		baseOversized:   baseOversized,
		scopes:          []map[string]*grok.GrokPattern{{}},
		oversizedScopes: []map[string]int{{}},
		safetyDiags:     safetyDiags,
	}
	w.walkStmts(stmts)
	return w.entries, w.safetyDiags
}

type grokAuditWalker struct {
	scriptName      string
	defaults        map[string]*grok.GrokPattern
	baseRawExtra    map[string]string
	baseLayers      []map[string]*grok.GrokPattern
	baseOversized   map[string]int
	scopes          []map[string]*grok.GrokPattern // outermost at index 0, innermost at end
	oversizedScopes []map[string]int
	entries         []GrokAuditEntry
	safetyDiags     []Diagnostic
}

func (w *grokAuditWalker) pushScope() {
	w.scopes = append(w.scopes, map[string]*grok.GrokPattern{})
	w.oversizedScopes = append(w.oversizedScopes, map[string]int{})
}

func (w *grokAuditWalker) popScope() {
	if len(w.scopes) > 1 {
		w.scopes = w.scopes[:len(w.scopes)-1]
		w.oversizedScopes = w.oversizedScopes[:len(w.oversizedScopes)-1]
	}
}

func (w *grokAuditWalker) mergedOversized(extra map[string]int) map[string]int {
	total := len(w.baseOversized) + len(extra)
	for _, sc := range w.oversizedScopes {
		total += len(sc)
	}
	if total == 0 {
		return nil
	}
	out := make(map[string]int, total)
	for k, v := range w.baseOversized {
		out[k] = v
	}
	for _, sc := range w.oversizedScopes {
		for k, v := range sc {
			out[k] = v
		}
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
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
		// Match Pipeline VM lexical scoping: fn bodies start with a fresh
		// add_pattern() scope stack and do NOT inherit top-level add_pattern().
		fn := n.FnDecl()
		for _, p := range fn.Params {
			w.walkNode(p.Default)
		}
		prevScopes := w.scopes
		prevOver := w.oversizedScopes
		w.scopes = []map[string]*grok.GrokPattern{{}}
		w.oversizedScopes = []map[string]int{{}}
		if fn.Body != nil {
			w.walkStmts(fn.Body.Stmts)
		}
		w.scopes = prevScopes
		w.oversizedScopes = prevOver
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
			topIdx := len(w.scopes) - 1
			storage := w.storageWithExtra(nil)
			over := w.mergedOversized(nil)
			if len(patVal) > maxAuditPatternBytes {
				w.oversizedScopes[topIdx][patName] = len(patVal)
				delete(w.scopes[topIdx], patName)
				w.safetyDiags = append(w.safetyDiags, Diagnostic{
					Line:    ce.NamePos.Ln,
					Col:     ce.NamePos.Col,
					Source:  "grok_audit",
					Message: fmt.Sprintf("add_pattern(%q) length %d exceeds audit cap of %d bytes", patName, len(patVal), maxAuditPatternBytes),
				})
				break
			}
			est, overRef, overSz := estimateExpandedBytes(patVal, storage, over)
			if overRef != "" || est > maxAuditExpandedPatternBytes {
				if overSz > est {
					est = overSz
				}
				w.oversizedScopes[topIdx][patName] = est
				delete(w.scopes[topIdx], patName)
				w.safetyDiags = append(w.safetyDiags, Diagnostic{
					Line:    ce.NamePos.Ln,
					Col:     ce.NamePos.Col,
					Source:  "grok_audit",
					Message: fmt.Sprintf("add_pattern(%q) expanded size (>= %d bytes) exceeds audit cap of %d bytes", patName, est, maxAuditExpandedPatternBytes),
				})
				break
			}
			// Denormalize immediately against currently visible scopes, matching
			// compile-time add_pattern() snapshot semantics.
			if deP, err := grok.DenormalizePattern(patVal, storage); err == nil && deP != nil {
				if len(deP.Denormalized()) > maxAuditExpandedPatternBytes {
					w.oversizedScopes[topIdx][patName] = len(deP.Denormalized())
					delete(w.scopes[topIdx], patName)
					w.safetyDiags = append(w.safetyDiags, Diagnostic{
						Line:    ce.NamePos.Ln,
						Col:     ce.NamePos.Col,
						Source:  "grok_audit",
						Message: fmt.Sprintf("add_pattern(%q) expanded size (%d bytes) exceeds audit cap of %d bytes", patName, len(deP.Denormalized()), maxAuditExpandedPatternBytes),
					})
				} else {
					w.scopes[topIdx][patName] = deP
					delete(w.oversizedScopes[topIdx], patName)
				}
			}
		}
	case "grok":
		pat, hasPat, target, extraRaw, dynamicExtra := extractGrokCallArgs(ce)
		var extraDenorm map[string]*grok.GrokPattern
		var extraOver map[string]int
		var extraOverErr string
		var extraOverBytes int
		var extraErr string
		remergedWithBase := false
		if len(extraRaw) > 0 {
			// Match runtime Arbiter semantics: merge raw request-level ExtraPatterns
			// underneath raw call-site extra_patterns BEFORE denormalization so a
			// call-site override of a leaf pattern expanding an unused ExtraPatterns
			// chain past 64 KiB is caught identically to runtime.
			mergedRaw := make(map[string]string, len(w.baseRawExtra)+len(extraRaw))
			for k, v := range w.baseRawExtra {
				mergedRaw[k] = v
			}
			for k, v := range extraRaw {
				mergedRaw[k] = v
			}
			remergedWithBase = true

			mergedBase := w.flattenVisibleWithoutBaseExtra()
			var invalid map[string]string
			extraDenorm, extraOver, invalid = denormalizeMapBounded(mergedRaw, mergedBase)
			if len(extraOver) > 0 {
				// Arbiter FnGrokCheck / DenormalizePatternsFromMap expands EVERY key
				// in extra_patterns even if pat never references it, so ANY oversized
				// entry must immediately fail the audit as critical.
				names := make([]string, 0, len(extraOver))
				for k := range extraOver {
					names = append(names, k)
				}
				sort.Strings(names)
				extraOverBytes = extraOver[names[0]]
				extraOverErr = fmt.Sprintf(
					"extra_patterns[%q] expanded size (>= %d bytes) exceeds audit cap of %d bytes",
					names[0], extraOverBytes, maxAuditExpandedPatternBytes,
				)
			} else if len(invalid) > 0 && !dynamicExtra {
				names := make([]string, 0, len(invalid))
				for k := range invalid {
					names = append(names, k)
				}
				sort.Strings(names)
				extraErr = fmt.Sprintf("invalid extra_patterns entry %q: %s", names[0], invalid[names[0]])
			}
		}
		if hasPat {
			var entry GrokAuditEntry
			if extraOverErr != "" {
				entry = GrokAuditEntry{
					Pattern:       pat,
					Valid:         false,
					ExpandedBytes: extraOverBytes,
					CompileError:  extraOverErr,
					Risk:          grok.RiskCritical.String(),
					Warnings:      []string{extraOverErr},
					Suggestions:   []string{"remove or simplify oversized entries in extra_patterns to prevent exponential regex expansion"},
				}
			} else {
				// NEVER skip auditing pat when extraErr != "": arbfuncs.lookupGrok
				// ignores DenormalizePatternsFromMap errors and still compiles pat,
				// so a critical/oversized main pattern must always be surfaced.
				var storage grok.PatternStorageIface
				if remergedWithBase {
					storage = w.storageWithMergedExtra(extraDenorm)
				} else {
					storage = w.storageWithExtra(extraDenorm)
				}
				entry = analyzeGrokWithStorage(pat, storage, w.mergedOversized(extraOver))
				if extraErr != "" {
					if entry.Risk == grok.RiskCritical.String() {
						entry.Warnings = append(entry.Warnings, extraErr)
					} else {
						entry.Valid = false
						entry.CompileError = extraErr
						entry.Risk = grok.RiskHigh.String()
					}
				}
			}

			if dynamicExtra {
				entry.DynamicExtraPatterns = true
				// When extra_patterns is dynamic (e.g. a variable) and the only issue is
				// an unresolved pattern reference, treat it as an informational audit note
				// rather than a static compile failure / high risk.
				if !entry.Valid && strings.TrimSpace(pat) != "" && entry.Risk != grok.RiskCritical.String() && isUnresolvedPatternErr(entry.CompileError) {
					entry.Valid = true
					entry.CompileError = ""
					entry.Risk = grok.RiskLow.String()
					entry.Warnings = append(entry.Warnings, "dynamic extra_patterns cannot be statically resolved; runtime pattern complexity was not fully audited")
				}
			}

			entry.Script = w.scriptName
			entry.Line = ce.NamePos.Ln
			entry.Col = ce.NamePos.Col
			entry.Target = target
			if !entry.Valid && entry.Risk == grok.RiskCritical.String() && entry.CompileError != "" {
				w.safetyDiags = append(w.safetyDiags, Diagnostic{
					Line:    entry.Line,
					Col:     entry.Col,
					Source:  "grok_audit",
					Message: entry.CompileError,
				})
			}
			w.entries = append(w.entries, entry)
		} else if extraOverErr != "" {
			w.safetyDiags = append(w.safetyDiags, Diagnostic{
				Line:    ce.NamePos.Ln,
				Col:     ce.NamePos.Col,
				Source:  "grok_audit",
				Message: extraOverErr,
			})
		}
	}
	for _, arg := range ce.Param {
		w.walkNode(arg)
	}
}

func isUnresolvedPatternErr(msg string) bool {
	low := strings.ToLower(msg)
	return strings.Contains(low, "no pattern found") ||
		strings.Contains(low, "not found") ||
		strings.Contains(low, "invalid pattern")
}

func (w *grokAuditWalker) flattenVisibleWithoutBaseExtra() map[string]*grok.GrokPattern {
	merged := make(map[string]*grok.GrokPattern, len(w.defaults)+8)
	for k, v := range w.defaults {
		merged[k] = v
	}
	for _, sc := range w.scopes {
		for k, v := range sc {
			merged[k] = v
		}
	}
	return merged
}

func (w *grokAuditWalker) storageWithMergedExtra(mergedExtra map[string]*grok.GrokPattern) layeredPatternStorage {
	layers := make([]map[string]*grok.GrokPattern, 0, 2+len(w.scopes))
	if len(mergedExtra) > 0 {
		layers = append(layers, mergedExtra)
	}
	for i := len(w.scopes) - 1; i >= 0; i-- {
		if len(w.scopes[i]) > 0 {
			layers = append(layers, w.scopes[i])
		}
	}
	if len(w.defaults) > 0 {
		layers = append(layers, w.defaults)
	}
	return layeredPatternStorage(layers)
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

func extractGrokCallArgs(ce *ast.CallExpr) (pattern string, hasPattern bool, target string, extra map[string]string, dynamicExtra bool) {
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
					hasPattern = true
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
				hasPattern = true
			}
		case 2:
			// Pipeline grok() takes trim_space (bool) at index 2; Arbiter grok() takes
			// extra_patterns (map or dynamic expression) at index 2.
			if p.NodeType != ast.TypeBoolLiteral {
				extraNode = p
			}
		}
		positionalIdx++
	}

	if extraNode != nil {
		if extraNode.NodeType == ast.TypeMapLiteral {
			extra, dynamicExtra = extractStaticStringMap(extraNode.MapLiteral())
		} else {
			dynamicExtra = true
		}
	}
	return pattern, hasPattern, target, extra, dynamicExtra
}

func extractStaticStringMap(ml *ast.MapLiteral) (map[string]string, bool) {
	if ml == nil || len(ml.KeyValeList) == 0 {
		return nil, false
	}
	out := make(map[string]string, len(ml.KeyValeList))
	dynamic := false
	for _, kv := range ml.KeyValeList {
		if kv[0] == nil || kv[1] == nil {
			dynamic = true
			continue
		}
		if kv[0].NodeType != ast.TypeStringLiteral {
			dynamic = true
			continue
		}
		k := kv[0].StringLiteral().Val
		switch kv[1].NodeType {
		case ast.TypeStringLiteral:
			out[k] = kv[1].StringLiteral().Val
		case ast.TypeIntegerLiteral, ast.TypeFloatLiteral, ast.TypeBoolLiteral, ast.TypeNilLiteral:
			delete(out, k)
		default:
			dynamic = true
		}
	}
	if len(out) == 0 {
		return nil, dynamic
	}
	return out, dynamic
}

func toInspectGrokAnalyses(entries []GrokAuditEntry) []inspect.ScriptGrokAnalysis {
	if len(entries) == 0 {
		return nil
	}
	out := make([]inspect.ScriptGrokAnalysis, 0, len(entries))
	for _, e := range entries {
		out = append(out, inspect.ScriptGrokAnalysis{
			Line:   e.Line,
			Col:    e.Col,
			Target: e.Target,
			Analysis: inspect.GrokAnalysis{
				Valid:                 e.Valid,
				Pattern:               e.Pattern,
				Expanded:              e.Expanded,
				ExpandedBytes:         e.ExpandedBytes,
				NumInst:               e.NumInst,
				NumCaptureGroups:      e.NumCaptureGroups,
				NamedCaptures:         e.NamedCaptures,
				AnchoredStart:         e.AnchoredStart,
				AnchoredEnd:           e.AnchoredEnd,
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
