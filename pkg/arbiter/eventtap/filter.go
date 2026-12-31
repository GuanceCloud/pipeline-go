// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

// Package eventtap implements Arbiter's event-driven subscription pre-filter tap,
// event-ID deduplication, per-partition late-data watermark guard, bounded
// backpressure dispatch queue, and IDKV entity context enrichment adapter.
package eventtap

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/contract"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/state"
)

// Canonical event sources accepted by Arbiter event tap subscriptions.
const (
	SourceLog      = "log"
	SourceTrace    = "trace"
	SourceRUM      = "rum"
	SourceSecurity = "security"
	SourceDeploy   = "deploy"
	SourceAgent    = "agent"
	SourceSignal   = "signal"
)

const (
	// DefaultMaxRegexInputBytes caps input string bytes evaluated by regexp predicates
	// to prevent CPU exhaustion on large untrusted log payloads.
	DefaultMaxRegexInputBytes = 4096
	// HardMaxRegexInputBytes is the upper bound allowed for MaxRegexInputBytes.
	HardMaxRegexInputBytes = 65536
	// MaxRegexPatternBytes caps compiled regexp pattern length.
	MaxRegexPatternBytes = 1024
)

// IsValidSource reports whether source is one of the 7 canonical event sources.
func IsValidSource(source string) bool {
	switch source {
	case SourceLog, SourceTrace, SourceRUM, SourceSecurity, SourceDeploy, SourceAgent, SourceSignal:
		return true
	default:
		return false
	}
}

// Event represents a normalized telemetry or security event entering the pre-filter tap.
type Event struct {
	EventID       string            `json:"event_id"`
	WorkspaceUUID string            `json:"workspace_uuid"`
	Source        string            `json:"source"`
	EventTimeMS   int64             `json:"event_time_ms"`
	IngestTimeMS  int64             `json:"ingest_time_ms"`
	EntityID      string            `json:"entity_id,omitempty"`
	EntityType    string            `json:"entity_type,omitempty"`
	PartitionKey  string            `json:"partition_key,omitempty"`
	Cursor        string            `json:"cursor,omitempty"`
	Tags          map[string]string `json:"tags,omitempty"`
	Fields        map[string]any    `json:"fields,omitempty"`
}

// Clone returns a deep copy of Event safe for concurrent reads and mutation.
func (e Event) Clone() Event {
	cp := e
	if e.Tags != nil {
		cp.Tags = make(map[string]string, len(e.Tags))
		for k, v := range e.Tags {
			cp.Tags[k] = v
		}
	}
	if e.Fields != nil {
		cp.Fields = cloneAnyMap(e.Fields, 0)
	}
	return cp
}

// PredicateTarget selects where a PreFilter predicate reads its candidate value.
type PredicateTarget string

const (
	// TargetAuto looks up Fields[key] first, falling back to Tags[key].
	TargetAuto PredicateTarget = ""
	// TargetTag reads exclusively from Event.Tags[key].
	TargetTag PredicateTarget = "tag"
	// TargetField reads exclusively from Event.Fields[key].
	TargetField PredicateTarget = "field"
	// TargetMeta reads top-level Event metadata (entity_id, entity_type, source, workspace_uuid, event_id, partition_key).
	TargetMeta PredicateTarget = "meta"
)

// MatchOp identifies a zero-VM pre-filter predicate operator.
type MatchOp string

const (
	OpEq       MatchOp = "eq"
	OpNeq      MatchOp = "neq"
	OpPrefix   MatchOp = "prefix"
	OpSuffix   MatchOp = "suffix"
	OpContains MatchOp = "contains"
	OpIn       MatchOp = "in"
	OpNotIn    MatchOp = "not_in"
	OpExists   MatchOp = "exists"
	OpGT       MatchOp = "gt"
	OpGTE      MatchOp = "gte"
	OpLT       MatchOp = "lt"
	OpLTE      MatchOp = "lte"
	OpRegex    MatchOp = "regex"
)

// Predicate defines a single structured condition evaluated by PreFilter.
type Predicate struct {
	Target PredicateTarget `json:"target,omitempty"`
	Key    string          `json:"key"`
	Op     MatchOp         `json:"op"`
	Value  any             `json:"value,omitempty"`
	Values []any           `json:"values,omitempty"`
}

// PreFilter declaratively defines fast, zero-VM-invocation event filtering rules.
type PreFilter struct {
	Workspaces         []string          `json:"workspaces,omitempty"`
	Sources            []string          `json:"sources,omitempty"`
	EntityTypes        []string          `json:"entity_types,omitempty"`
	TagEquals          map[string]string `json:"tag_equals,omitempty"`
	FieldEquals        map[string]any    `json:"field_equals,omitempty"`
	Conditions         []Predicate       `json:"conditions,omitempty"`
	MaxRegexInputBytes int               `json:"max_regex_input_bytes,omitempty"`
}

// Subscription binds a PreFilter and Arbiter detection rule script/contract for event routing.
type Subscription struct {
	ID                  string                   `json:"id"`
	WorkspaceUUID       string                   `json:"workspace_uuid,omitempty"`
	Mode                string                   `json:"mode,omitempty"`
	RuleID              string                   `json:"rule_id,omitempty"`
	RuleVersion         uint64                   `json:"rule_version,omitempty"`
	StateEpoch          uint64                   `json:"state_epoch,omitempty"`
	TenantEpoch         uint64                   `json:"tenant_epoch,omitempty"`
	Profile             execctx.ExecutionProfile `json:"profile,omitempty"`
	ScriptName          string                   `json:"script_name,omitempty"`
	Script              string                   `json:"script,omitempty"`
	Contract            *contract.Contract       `json:"contract,omitempty"`
	Filter              PreFilter                `json:"filter,omitempty"`
	PartitionBy         string                   `json:"partition_by,omitempty"`
	DisableEntityEnrich bool                     `json:"disable_entity_enrich,omitempty"`
	AllowedLatenessMS   int64                    `json:"allowed_lateness_ms,omitempty"`
	Fuel                int64                    `json:"fuel,omitempty"`
	MaxCallDepth        int                      `json:"max_call_depth,omitempty"`
	MaxMemoryBytes      int64                    `json:"max_memory_bytes,omitempty"`
}

// Clone returns a deep copy of Subscription (sharing the immutable Contract pointer if any).
func (s Subscription) Clone() Subscription {
	cp := s
	cp.Filter = s.Filter.clone()
	return cp
}

func (f PreFilter) clone() PreFilter {
	cp := PreFilter{
		MaxRegexInputBytes: f.MaxRegexInputBytes,
	}
	if f.Workspaces != nil {
		cp.Workspaces = append([]string(nil), f.Workspaces...)
	}
	if f.Sources != nil {
		cp.Sources = append([]string(nil), f.Sources...)
	}
	if f.EntityTypes != nil {
		cp.EntityTypes = append([]string(nil), f.EntityTypes...)
	}
	if f.TagEquals != nil {
		cp.TagEquals = make(map[string]string, len(f.TagEquals))
		for k, v := range f.TagEquals {
			cp.TagEquals[k] = v
		}
	}
	if f.FieldEquals != nil {
		cp.FieldEquals = cloneAnyMap(f.FieldEquals, 0)
	}
	if f.Conditions != nil {
		cp.Conditions = make([]Predicate, len(f.Conditions))
		for i, c := range f.Conditions {
			p := c
			p.Value = cloneAnyVal(c.Value, 0)
			if c.Values != nil {
				p.Values = make([]any, len(c.Values))
				for j, v := range c.Values {
					p.Values[j] = cloneAnyVal(v, 0)
				}
			}
			cp.Conditions[i] = p
		}
	}
	return cp
}

type tagEqCheck struct {
	key string
	val string
}

type fieldEqCheck struct {
	key     string
	raw     any
	numVal  float64
	isNum   bool
	strVal  string
	isStr   bool
	boolVal bool
	isBool  bool
}

type compiledPredicate struct {
	target     PredicateTarget
	key        string
	op         MatchOp
	rawVal     any
	strVal     string
	numVal     float64
	isNum      bool
	boolVal    bool
	isBool     bool
	strSet     map[string]struct{}
	numSet     map[float64]struct{}
	boolSet    map[bool]struct{}
	re         *regexp.Regexp
	maxInput   int
	wantExists bool
}

// CompiledFilter is an immutable, pre-indexed, zero-VM event matcher safe for concurrent use.
type CompiledFilter struct {
	workspaces         map[string]struct{}
	sources            map[string]struct{}
	entityTypes        map[string]struct{}
	tagEquals          []tagEqCheck
	fieldEquals        []fieldEqCheck
	fastConditions     []compiledPredicate
	regexConditions    []compiledPredicate
	maxRegexInputBytes int
}

// Compile validates and compiles a PreFilter into an immutable CompiledFilter.
func (f PreFilter) Compile() (*CompiledFilter, error) {
	maxIn := f.MaxRegexInputBytes
	if maxIn <= 0 {
		maxIn = DefaultMaxRegexInputBytes
	}
	if maxIn > HardMaxRegexInputBytes {
		return nil, fmt.Errorf("eventtap prefilter: max_regex_input_bytes %d exceeds hard cap %d", maxIn, HardMaxRegexInputBytes)
	}

	cf := &CompiledFilter{
		maxRegexInputBytes: maxIn,
	}

	if len(f.Workspaces) > 0 {
		cf.workspaces = make(map[string]struct{}, len(f.Workspaces))
		for _, ws := range f.Workspaces {
			if ws == "" {
				return nil, errors.New("eventtap prefilter: workspaces allowlist must not contain empty string")
			}
			cf.workspaces[ws] = struct{}{}
		}
	}
	if len(f.Sources) > 0 {
		cf.sources = make(map[string]struct{}, len(f.Sources))
		for _, src := range f.Sources {
			if src == "" {
				return nil, errors.New("eventtap prefilter: sources allowlist must not contain empty string")
			}
			cf.sources[src] = struct{}{}
		}
	}
	if len(f.EntityTypes) > 0 {
		cf.entityTypes = make(map[string]struct{}, len(f.EntityTypes))
		for _, et := range f.EntityTypes {
			if et == "" {
				return nil, errors.New("eventtap prefilter: entity_types allowlist must not contain empty string")
			}
			cf.entityTypes[et] = struct{}{}
		}
	}

	if len(f.TagEquals) > 0 {
		keys := make([]string, 0, len(f.TagEquals))
		for k := range f.TagEquals {
			if k == "" {
				return nil, errors.New("eventtap prefilter: tag_equals key must not be empty")
			}
			keys = append(keys, k)
		}
		sort.Strings(keys)
		cf.tagEquals = make([]tagEqCheck, 0, len(keys))
		for _, k := range keys {
			cf.tagEquals = append(cf.tagEquals, tagEqCheck{key: k, val: f.TagEquals[k]})
		}
	}

	if len(f.FieldEquals) > 0 {
		keys := make([]string, 0, len(f.FieldEquals))
		for k := range f.FieldEquals {
			if k == "" {
				return nil, errors.New("eventtap prefilter: field_equals key must not be empty")
			}
			keys = append(keys, k)
		}
		sort.Strings(keys)
		cf.fieldEquals = make([]fieldEqCheck, 0, len(keys))
		for _, k := range keys {
			v := f.FieldEquals[k]
			fc := fieldEqCheck{key: k, raw: v}
			if n, ok := toStrictNumber(v); ok {
				fc.numVal = n
				fc.isNum = true
			} else if s, ok := v.(string); ok {
				fc.strVal = s
				fc.isStr = true
			} else if b, ok := v.(bool); ok {
				fc.boolVal = b
				fc.isBool = true
			}
			cf.fieldEquals = append(cf.fieldEquals, fc)
		}
	}

	for i, p := range f.Conditions {
		cp, err := compilePredicate(p, maxIn)
		if err != nil {
			return nil, fmt.Errorf("eventtap prefilter condition[%d]: %w", i, err)
		}
		if cp.op == OpRegex {
			cf.regexConditions = append(cf.regexConditions, cp)
		} else {
			cf.fastConditions = append(cf.fastConditions, cp)
		}
	}

	return cf, nil
}

func compilePredicate(p Predicate, maxRegexInput int) (compiledPredicate, error) {
	if p.Key == "" {
		return compiledPredicate{}, errors.New("key must not be empty")
	}
	switch p.Target {
	case TargetAuto, TargetTag, TargetField, TargetMeta:
	default:
		return compiledPredicate{}, fmt.Errorf("unsupported predicate target %q", p.Target)
	}

	cp := compiledPredicate{
		target:   p.Target,
		key:      p.Key,
		op:       p.Op,
		rawVal:   p.Value,
		maxInput: maxRegexInput,
	}

	switch p.Op {
	case OpEq, OpNeq:
		if n, ok := toStrictNumber(p.Value); ok {
			cp.numVal = n
			cp.isNum = true
		} else if s, ok := p.Value.(string); ok {
			cp.strVal = s
		} else if b, ok := p.Value.(bool); ok {
			cp.boolVal = b
			cp.isBool = true
		} else if p.Value == nil {
			return compiledPredicate{}, fmt.Errorf("op %q requires non-nil value", p.Op)
		} else {
			cp.strVal = fmt.Sprint(p.Value)
		}

	case OpPrefix, OpSuffix, OpContains:
		s, ok := toStringStrict(p.Value)
		if !ok {
			return compiledPredicate{}, fmt.Errorf("op %q requires string value", p.Op)
		}
		cp.strVal = s

	case OpIn, OpNotIn:
		vals := p.Values
		if len(vals) == 0 && p.Value != nil {
			switch tv := p.Value.(type) {
			case []string:
				vals = make([]any, len(tv))
				for i, s := range tv {
					vals[i] = s
				}
			case []any:
				vals = tv
			default:
				vals = []any{p.Value}
			}
		}
		if len(vals) == 0 {
			return compiledPredicate{}, fmt.Errorf("op %q requires non-empty values", p.Op)
		}
		for _, v := range vals {
			if n, ok := toStrictNumber(v); ok {
				if cp.numSet == nil {
					cp.numSet = make(map[float64]struct{}, len(vals))
				}
				cp.numSet[n] = struct{}{}
				if cp.strSet == nil {
					cp.strSet = make(map[string]struct{}, len(vals))
				}
				cp.strSet[strconv.FormatFloat(n, 'f', -1, 64)] = struct{}{}
			} else if b, ok := v.(bool); ok {
				if cp.boolSet == nil {
					cp.boolSet = make(map[bool]struct{}, 2)
				}
				cp.boolSet[b] = struct{}{}
			} else if s, ok := toStringStrict(v); ok {
				if cp.strSet == nil {
					cp.strSet = make(map[string]struct{}, len(vals))
				}
				cp.strSet[s] = struct{}{}
			} else {
				return compiledPredicate{}, fmt.Errorf("op %q unsupported set member type %T", p.Op, v)
			}
		}

	case OpExists:
		cp.wantExists = true
		if b, ok := p.Value.(bool); ok {
			cp.wantExists = b
		}

	case OpGT, OpGTE, OpLT, OpLTE:
		n, ok := toFloat64(p.Value)
		if !ok || math.IsNaN(n) || math.IsInf(n, 0) {
			return compiledPredicate{}, fmt.Errorf("op %q requires finite numeric value", p.Op)
		}
		cp.numVal = n
		cp.isNum = true

	case OpRegex:
		pattern, ok := p.Value.(string)
		if !ok || pattern == "" {
			return compiledPredicate{}, errors.New("op regex requires non-empty string pattern")
		}
		if len(pattern) > MaxRegexPatternBytes {
			return compiledPredicate{}, fmt.Errorf("regex pattern length %d exceeds cap %d", len(pattern), MaxRegexPatternBytes)
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			return compiledPredicate{}, fmt.Errorf("invalid regex %q: %w", pattern, err)
		}
		cp.re = re

	default:
		return compiledPredicate{}, fmt.Errorf("unsupported match operator %q", p.Op)
	}

	return cp, nil
}

// Match evaluates all compiled pre-filter constraints against ev without invoking any VM.
func (cf *CompiledFilter) Match(ev Event) bool {
	if cf == nil {
		return true
	}
	if len(cf.workspaces) > 0 {
		if _, ok := cf.workspaces[ev.WorkspaceUUID]; !ok {
			return false
		}
	}
	if len(cf.sources) > 0 {
		if _, ok := cf.sources[ev.Source]; !ok {
			return false
		}
	}
	if len(cf.entityTypes) > 0 {
		if _, ok := cf.entityTypes[ev.EntityType]; !ok {
			return false
		}
	}
	for i := range cf.tagEquals {
		chk := cf.tagEquals[i]
		v, ok := ev.Tags[chk.key]
		if !ok || v != chk.val {
			return false
		}
	}
	for i := range cf.fieldEquals {
		chk := cf.fieldEquals[i]
		v, ok := ev.Fields[chk.key]
		if !ok || !chk.matches(v) {
			return false
		}
	}
	for i := range cf.fastConditions {
		if !cf.fastConditions[i].eval(ev) {
			return false
		}
	}
	for i := range cf.regexConditions {
		if !cf.regexConditions[i].eval(ev) {
			return false
		}
	}
	return true
}

// matchAfterRoute evaluates all filter constraints except Workspace/Source (already guaranteed by Router index).
func (cf *CompiledFilter) matchAfterRoute(ev Event) bool {
	if cf == nil {
		return true
	}
	if len(cf.entityTypes) > 0 {
		if _, ok := cf.entityTypes[ev.EntityType]; !ok {
			return false
		}
	}
	for i := range cf.tagEquals {
		chk := cf.tagEquals[i]
		v, ok := ev.Tags[chk.key]
		if !ok || v != chk.val {
			return false
		}
	}
	for i := range cf.fieldEquals {
		chk := cf.fieldEquals[i]
		v, ok := ev.Fields[chk.key]
		if !ok || !chk.matches(v) {
			return false
		}
	}
	for i := range cf.fastConditions {
		if !cf.fastConditions[i].eval(ev) {
			return false
		}
	}
	for i := range cf.regexConditions {
		if !cf.regexConditions[i].eval(ev) {
			return false
		}
	}
	return true
}

func (fc fieldEqCheck) matches(v any) bool {
	if v == nil {
		return fc.raw == nil
	}
	if fc.isNum {
		n, ok := toFloat64(v)
		return ok && !math.IsNaN(n) && n == fc.numVal
	}
	if fc.isStr {
		s, ok := toStringStrict(v)
		return ok && s == fc.strVal
	}
	if fc.isBool {
		b, ok := v.(bool)
		return ok && b == fc.boolVal
	}
	return fmt.Sprint(v) == fmt.Sprint(fc.raw)
}

func lookupEventValue(ev Event, target PredicateTarget, key string) (any, bool) {
	switch target {
	case TargetTag:
		if ev.Tags == nil {
			return nil, false
		}
		v, ok := ev.Tags[key]
		return v, ok
	case TargetField:
		if ev.Fields == nil {
			return nil, false
		}
		v, ok := ev.Fields[key]
		if !ok || v == nil {
			return nil, false
		}
		return v, true
	case TargetMeta:
		switch key {
		case "event_id":
			return ev.EventID, ev.EventID != ""
		case "workspace_uuid":
			return ev.WorkspaceUUID, ev.WorkspaceUUID != ""
		case "source":
			return ev.Source, ev.Source != ""
		case "entity_id":
			return ev.EntityID, ev.EntityID != ""
		case "entity_type":
			return ev.EntityType, ev.EntityType != ""
		case "partition_key":
			return ev.PartitionKey, ev.PartitionKey != ""
		case "event_time_ms":
			return ev.EventTimeMS, true
		case "ingest_time_ms":
			return ev.IngestTimeMS, true
		default:
			return nil, false
		}
	default: // TargetAuto: Fields first (preserves numeric/bool types), then Tags.
		if ev.Fields != nil {
			if v, ok := ev.Fields[key]; ok && v != nil {
				return v, true
			}
		}
		if ev.Tags != nil {
			if v, ok := ev.Tags[key]; ok {
				return v, true
			}
		}
		return nil, false
	}
}

func (cp *compiledPredicate) eval(ev Event) bool {
	val, exists := lookupEventValue(ev, cp.target, cp.key)
	if cp.op == OpExists {
		return exists == cp.wantExists
	}
	if !exists {
		return cp.op == OpNeq || cp.op == OpNotIn
	}

	switch cp.op {
	case OpEq:
		return cp.equals(val)
	case OpNeq:
		return !cp.equals(val)
	case OpPrefix:
		s, ok := toStringStrict(val)
		return ok && strings.HasPrefix(s, cp.strVal)
	case OpSuffix:
		s, ok := toStringStrict(val)
		return ok && strings.HasSuffix(s, cp.strVal)
	case OpContains:
		s, ok := toStringStrict(val)
		return ok && strings.Contains(s, cp.strVal)
	case OpIn:
		return cp.inSet(val)
	case OpNotIn:
		return !cp.inSet(val)
	case OpGT:
		n, ok := toFloat64(val)
		return ok && !math.IsNaN(n) && n > cp.numVal
	case OpGTE:
		n, ok := toFloat64(val)
		return ok && !math.IsNaN(n) && n >= cp.numVal
	case OpLT:
		n, ok := toFloat64(val)
		return ok && !math.IsNaN(n) && n < cp.numVal
	case OpLTE:
		n, ok := toFloat64(val)
		return ok && !math.IsNaN(n) && n <= cp.numVal
	case OpRegex:
		s, ok := toStringStrict(val)
		if !ok || len(s) > cp.maxInput {
			return false
		}
		return cp.re.MatchString(s)
	default:
		return false
	}
}

func (cp *compiledPredicate) equals(val any) bool {
	if cp.isNum {
		n, ok := toFloat64(val)
		return ok && !math.IsNaN(n) && n == cp.numVal
	}
	if cp.isBool {
		b, ok := val.(bool)
		return ok && b == cp.boolVal
	}
	if s, ok := toStringStrict(val); ok {
		return s == cp.strVal
	}
	return fmt.Sprint(val) == cp.strVal
}

func (cp *compiledPredicate) inSet(val any) bool {
	if len(cp.numSet) > 0 {
		if n, ok := toFloat64(val); ok && !math.IsNaN(n) {
			if _, hit := cp.numSet[n]; hit {
				return true
			}
		}
	}
	if len(cp.boolSet) > 0 {
		if b, ok := val.(bool); ok {
			if _, hit := cp.boolSet[b]; hit {
				return true
			}
		}
	}
	if len(cp.strSet) > 0 {
		if s, ok := toStringStrict(val); ok {
			if _, hit := cp.strSet[s]; hit {
				return true
			}
		}
	}
	return false
}

func toStrictNumber(v any) (float64, bool) {
	switch tv := v.(type) {
	case int:
		return float64(tv), true
	case int8:
		return float64(tv), true
	case int16:
		return float64(tv), true
	case int32:
		return float64(tv), true
	case int64:
		return float64(tv), true
	case uint:
		return float64(tv), true
	case uint8:
		return float64(tv), true
	case uint16:
		return float64(tv), true
	case uint32:
		return float64(tv), true
	case uint64:
		return float64(tv), true
	case float32:
		f := float64(tv)
		return f, !math.IsNaN(f) && !math.IsInf(f, 0)
	case float64:
		return tv, !math.IsNaN(tv) && !math.IsInf(tv, 0)
	case json.Number:
		f, err := tv.Float64()
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	default:
		return 0, false
	}
}

func toFloat64(v any) (float64, bool) {
	if n, ok := toStrictNumber(v); ok {
		return n, true
	}
	if s, ok := v.(string); ok {
		s = strings.TrimSpace(s)
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	}
	return 0, false
}

func toStringStrict(v any) (string, bool) {
	switch tv := v.(type) {
	case string:
		return tv, true
	case []byte:
		return string(tv), true
	case json.Number:
		return tv.String(), true
	default:
		return "", false
	}
}

// CompiledSubscription pairs a validated Subscription with its compiled PreFilter and routing keys.
type CompiledSubscription struct {
	Subscription        Subscription
	Filter              *CompiledFilter
	EffectiveWorkspaces []string
	EffectiveSources    []string
	EffectiveLatenessMS int64
	HasCustomLateness   bool
}

// Match evaluates the full CompiledFilter against ev.
func (cs *CompiledSubscription) Match(ev Event) bool {
	if cs == nil {
		return false
	}
	if cs.Subscription.WorkspaceUUID != "" && ev.WorkspaceUUID != cs.Subscription.WorkspaceUUID {
		return false
	}
	return cs.Filter.Match(ev)
}

// CompileSubscription validates and compiles a Subscription for Router and Dispatcher execution.
func CompileSubscription(sub Subscription) (*CompiledSubscription, error) {
	if strings.TrimSpace(sub.ID) == "" {
		return nil, errors.New("eventtap: subscription id must not be empty")
	}
	if sub.Profile != "" && !sub.Profile.Valid() {
		return nil, fmt.Errorf("eventtap: subscription %q invalid profile %q", sub.ID, sub.Profile)
	}
	if sub.Contract != nil {
		if report := contract.ValidateContract(sub.Contract); !report.Valid {
			if len(report.Issues) > 0 {
				return nil, fmt.Errorf("eventtap: subscription %q invalid contract (%s): %s", sub.ID, report.Issues[0].Code, report.Issues[0].Message)
			}
			return nil, fmt.Errorf("eventtap: subscription %q invalid contract", sub.ID)
		}
	}
	if sub.AllowedLatenessMS < 0 {
		return nil, fmt.Errorf("eventtap: subscription %q allowed_lateness_ms must be >= 0", sub.ID)
	}

	cloned := sub.Clone()
	if cloned.RuleID == "" {
		if cloned.Contract != nil && cloned.Contract.ID != "" {
			cloned.RuleID = cloned.Contract.ID
		} else {
			cloned.RuleID = cloned.ID
		}
	}
	if cloned.Mode == "" {
		cloned.Mode = "siem"
	}
	if cloned.StateEpoch == 0 {
		if cloned.Contract != nil && cloned.Contract.StateEpoch > 0 {
			cloned.StateEpoch = cloned.Contract.StateEpoch
		} else {
			cloned.StateEpoch = 1
		}
	}
	if cloned.RuleVersion == 0 && cloned.Contract != nil {
		cloned.RuleVersion = cloned.Contract.Version
	}
	if cloned.ScriptName == "" {
		cloned.ScriptName = cloned.RuleID + ".p"
	}

	cf, err := cloned.Filter.Compile()
	if err != nil {
		return nil, fmt.Errorf("eventtap: subscription %q filter: %w", cloned.ID, err)
	}

	// Derive effective workspace index set (intersect Subscription.WorkspaceUUID and Filter.Workspaces if both set).
	var effWS []string
	if cloned.WorkspaceUUID != "" {
		if len(cf.workspaces) > 0 {
			if _, ok := cf.workspaces[cloned.WorkspaceUUID]; !ok {
				return nil, fmt.Errorf("eventtap: subscription %q workspace %q not in filter.workspaces", cloned.ID, cloned.WorkspaceUUID)
			}
		}
		effWS = []string{cloned.WorkspaceUUID}
		if cf.workspaces == nil {
			cf.workspaces = map[string]struct{}{cloned.WorkspaceUUID: {}}
		}
	} else if len(cf.workspaces) > 0 {
		effWS = make([]string, 0, len(cf.workspaces))
		for ws := range cf.workspaces {
			effWS = append(effWS, ws)
		}
		sort.Strings(effWS)
	}

	var effSrc []string
	if len(cf.sources) > 0 {
		effSrc = make([]string, 0, len(cf.sources))
		for src := range cf.sources {
			effSrc = append(effSrc, src)
		}
		sort.Strings(effSrc)
	}

	var effLatMS int64
	hasCustomLat := false
	if cloned.AllowedLatenessMS > 0 {
		effLatMS = cloned.AllowedLatenessMS
		hasCustomLat = true
	} else if cloned.Contract != nil && cloned.Contract.Execution.AllowedLateness != "" {
		latMS, err := contract.ParseDurationMS(cloned.Contract.Execution.AllowedLateness)
		if err != nil || latMS < 0 {
			return nil, fmt.Errorf("eventtap: subscription %q invalid contract allowed_lateness %q", cloned.ID, cloned.Contract.Execution.AllowedLateness)
		}
		effLatMS = latMS
		hasCustomLat = true
	}

	return &CompiledSubscription{
		Subscription:        cloned,
		Filter:              cf,
		EffectiveWorkspaces: effWS,
		EffectiveSources:    effSrc,
		EffectiveLatenessMS: effLatMS,
		HasCustomLateness:   hasCustomLat,
	}, nil
}

type routeKey struct {
	workspace string
	source    string
}

type routerSnapshot struct {
	byID        map[string]*CompiledSubscription
	exact       map[routeKey][]*CompiledSubscription
	byWorkspace map[string][]*CompiledSubscription
	bySource    map[string][]*CompiledSubscription
	global      []*CompiledSubscription
}

// Router indexes compiled subscriptions by (WorkspaceUUID, Source) for lock-free,
// nanosecond-scale multi-rule fan-out routing.
type Router struct {
	mu   sync.Mutex
	subs map[string]*CompiledSubscription
	snap atomic.Pointer[routerSnapshot]
}

// NewRouter creates an empty thread-safe event Router.
func NewRouter() *Router {
	r := &Router{
		subs: make(map[string]*CompiledSubscription),
	}
	r.snap.Store(&routerSnapshot{
		byID:  make(map[string]*CompiledSubscription),
		exact: make(map[routeKey][]*CompiledSubscription),
	})
	return r
}

// Register compiles and adds (or atomically replaces by ID) a Subscription in the Router.
func (r *Router) Register(sub Subscription) error {
	cs, err := CompileSubscription(sub)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.subs[cs.Subscription.ID] = cs
	r.rebuildLocked()
	r.mu.Unlock()
	return nil
}

// Unregister removes a Subscription by ID. Returns true if it existed.
func (r *Router) Unregister(subID string) bool {
	r.mu.Lock()
	if _, ok := r.subs[subID]; !ok {
		r.mu.Unlock()
		return false
	}
	delete(r.subs, subID)
	r.rebuildLocked()
	r.mu.Unlock()
	return true
}

// ReplaceAll atomically compiles and replaces the entire active subscription set.
func (r *Router) ReplaceAll(subs []Subscription) error {
	compiled := make(map[string]*CompiledSubscription, len(subs))
	for _, sub := range subs {
		cs, err := CompileSubscription(sub)
		if err != nil {
			return err
		}
		if _, dup := compiled[cs.Subscription.ID]; dup {
			return fmt.Errorf("eventtap: duplicate subscription id %q", cs.Subscription.ID)
		}
		compiled[cs.Subscription.ID] = cs
	}
	r.mu.Lock()
	r.subs = compiled
	r.rebuildLocked()
	r.mu.Unlock()
	return nil
}

// Get returns a compiled subscription by ID.
func (r *Router) Get(subID string) (*CompiledSubscription, bool) {
	snap := r.snap.Load()
	if snap == nil {
		return nil, false
	}
	cs, ok := snap.byID[subID]
	return cs, ok
}

// List returns all registered subscriptions sorted deterministically by ID.
func (r *Router) List() []*CompiledSubscription {
	snap := r.snap.Load()
	if snap == nil || len(snap.byID) == 0 {
		return nil
	}
	out := make([]*CompiledSubscription, 0, len(snap.byID))
	for _, cs := range snap.byID {
		out = append(out, cs)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Subscription.ID < out[j].Subscription.ID
	})
	return out
}

// Len returns the number of active subscriptions in the Router.
func (r *Router) Len() int {
	snap := r.snap.Load()
	if snap == nil {
		return 0
	}
	return len(snap.byID)
}

func (r *Router) rebuildLocked() {
	next := &routerSnapshot{
		byID:        make(map[string]*CompiledSubscription, len(r.subs)),
		exact:       make(map[routeKey][]*CompiledSubscription),
		byWorkspace: make(map[string][]*CompiledSubscription),
		bySource:    make(map[string][]*CompiledSubscription),
	}

	ordered := make([]*CompiledSubscription, 0, len(r.subs))
	for _, cs := range r.subs {
		ordered = append(ordered, cs)
	}
	sort.Slice(ordered, func(i, j int) bool {
		return ordered[i].Subscription.ID < ordered[j].Subscription.ID
	})

	for _, cs := range ordered {
		next.byID[cs.Subscription.ID] = cs
		hasWS := len(cs.EffectiveWorkspaces) > 0
		hasSrc := len(cs.EffectiveSources) > 0
		switch {
		case hasWS && hasSrc:
			for _, ws := range cs.EffectiveWorkspaces {
				for _, src := range cs.EffectiveSources {
					rk := routeKey{workspace: ws, source: src}
					next.exact[rk] = append(next.exact[rk], cs)
				}
			}
		case hasWS && !hasSrc:
			for _, ws := range cs.EffectiveWorkspaces {
				next.byWorkspace[ws] = append(next.byWorkspace[ws], cs)
			}
		case !hasWS && hasSrc:
			for _, src := range cs.EffectiveSources {
				next.bySource[src] = append(next.bySource[src], cs)
			}
		default:
			next.global = append(next.global, cs)
		}
	}

	r.snap.Store(next)
}

// Match returns all subscriptions whose PreFilter matches ev.
// Non-matching events on indexed workspaces/sources exit in a single map lookup with zero allocations.
func (r *Router) Match(ev Event) []*CompiledSubscription {
	return r.MatchInto(ev, nil)
}

// MatchInto appends all subscriptions matching ev into dst and returns the resulting slice.
func (r *Router) MatchInto(ev Event, dst []*CompiledSubscription) []*CompiledSubscription {
	snap := r.snap.Load()
	if snap == nil {
		return dst
	}

	if len(snap.exact) > 0 {
		if bucket := snap.exact[routeKey{workspace: ev.WorkspaceUUID, source: ev.Source}]; len(bucket) > 0 {
			for _, cs := range bucket {
				if cs.Filter.matchAfterRoute(ev) {
					dst = append(dst, cs)
				}
			}
		}
	}
	if len(snap.byWorkspace) > 0 {
		if bucket := snap.byWorkspace[ev.WorkspaceUUID]; len(bucket) > 0 {
			for _, cs := range bucket {
				if cs.Filter.matchAfterRoute(ev) {
					dst = append(dst, cs)
				}
			}
		}
	}
	if len(snap.bySource) > 0 {
		if bucket := snap.bySource[ev.Source]; len(bucket) > 0 {
			for _, cs := range bucket {
				if cs.Filter.matchAfterRoute(ev) {
					dst = append(dst, cs)
				}
			}
		}
	}
	if len(snap.global) > 0 {
		for _, cs := range snap.global {
			if cs.Filter.matchAfterRoute(ev) {
				dst = append(dst, cs)
			}
		}
	}
	return dst
}

// ResolvePartitionKey computes the logical state partition key for an (Event, Subscription) pair.
func ResolvePartitionKey(ev Event, sub Subscription) string {
	switch {
	case sub.PartitionBy == "entity":
		if ev.EntityID != "" {
			return ev.EntityID
		}
	case strings.HasPrefix(sub.PartitionBy, "tag:"):
		k := strings.TrimPrefix(sub.PartitionBy, "tag:")
		if ev.Tags != nil {
			if v := ev.Tags[k]; v != "" {
				return v
			}
		}
	case strings.HasPrefix(sub.PartitionBy, "field:"):
		k := strings.TrimPrefix(sub.PartitionBy, "field:")
		if ev.Fields != nil {
			if v, ok := ev.Fields[k]; ok && v != nil {
				if s := fmt.Sprint(v); s != "" {
					return s
				}
			}
		}
	case sub.PartitionBy != "" && sub.PartitionBy != "rule":
		return sub.PartitionBy
	}
	if ev.PartitionKey != "" {
		return ev.PartitionKey
	}
	return "__rule__"
}

// PartitionKeyFor derives the canonical state.PartitionKey targeted by (ev, sub).
func PartitionKeyFor(ev Event, sub Subscription) state.PartitionKey {
	ws := ev.WorkspaceUUID
	if ws == "" {
		ws = sub.WorkspaceUUID
	}
	mode := sub.Mode
	if mode == "" {
		mode = "siem"
	}
	ruleID := sub.RuleID
	if ruleID == "" {
		if sub.Contract != nil && sub.Contract.ID != "" {
			ruleID = sub.Contract.ID
		} else {
			ruleID = sub.ID
		}
	}
	epoch := sub.StateEpoch
	if epoch == 0 {
		if sub.Contract != nil && sub.Contract.StateEpoch > 0 {
			epoch = sub.Contract.StateEpoch
		} else {
			epoch = 1
		}
	}
	return state.PartitionKey{
		WorkspaceUUID: ws,
		Mode:          mode,
		RuleID:        ruleID,
		PartitionKey:  ResolvePartitionKey(ev, sub),
		StateEpoch:    epoch,
	}
}

const maxCloneDepth = 64

func cloneAnyMap(src map[string]any, depth int) map[string]any {
	if src == nil {
		return nil
	}
	if depth >= maxCloneDepth {
		return map[string]any{}
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = cloneAnyVal(v, depth+1)
	}
	return dst
}

func cloneAnyVal(v any, depth int) any {
	if depth >= maxCloneDepth {
		return nil
	}
	switch tv := v.(type) {
	case map[string]any:
		return cloneAnyMap(tv, depth)
	case map[string]string:
		cp := make(map[string]string, len(tv))
		for k, val := range tv {
			cp[k] = val
		}
		return cp
	case []any:
		cp := make([]any, len(tv))
		for i, elem := range tv {
			cp[i] = cloneAnyVal(elem, depth+1)
		}
		return cp
	case []string:
		return append([]string(nil), tv...)
	case []byte:
		cp := make([]byte, len(tv))
		copy(cp, tv)
		return cp
	default:
		return v
	}
}
