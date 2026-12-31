// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

// Package execctx defines execution profiles, deterministic clocks, side-effect
// policies, and immutable execution metadata shared across Arbiter runtime packages.
package execctx

import (
	"fmt"
	"sync"
	"time"
)

// ExecutionProfile controls which built-in capabilities and side effects are
// allowed for a single Arbiter script run.
type ExecutionProfile string

const (
	ProfileLegacy ExecutionProfile = "legacy"
	ProfileDetect ExecutionProfile = "detect"
	ProfileJudge  ExecutionProfile = "judge"
	ProfileReplay ExecutionProfile = "replay"
	ProfileShadow ExecutionProfile = "shadow"
)

// Valid reports whether p is one of the 5 canonical execution profiles.
func (p ExecutionProfile) Valid() bool {
	switch p {
	case ProfileLegacy, ProfileDetect, ProfileJudge, ProfileReplay, ProfileShadow:
		return true
	default:
		return false
	}
}

// AllowsStateWrite reports whether persistent/window state writes are permitted
// to commit to production storage. Replay and Shadow only write into isolated CoW sandboxes.
func (p ExecutionProfile) AllowsStateWrite() bool {
	return p == ProfileDetect
}

// AllowsModelUpdate reports whether model_eval_update may mutate production baselines.
func (p ExecutionProfile) AllowsModelUpdate() bool {
	return p == ProfileDetect
}

// IsIsolated reports whether execution runs in a zero-production-side-effect sandbox.
func (p ExecutionProfile) IsIsolated() bool {
	return p == ProfileReplay || p == ProfileShadow
}

// SideEffectAction defines how external side effects (HTTP, Func, PushLog, Signal) are handled.
type SideEffectAction string

const (
	SideEffectAllow  SideEffectAction = "allow"
	SideEffectRecord SideEffectAction = "record"
	SideEffectDeny   SideEffectAction = "deny"
)

// SideEffectPolicy governs external call interception per execution.
type SideEffectPolicy struct {
	HTTPRequest SideEffectAction `json:"http_request" yaml:"http_request"`
	CallFunc    SideEffectAction `json:"call_func" yaml:"call_func"`
	PushLog     SideEffectAction `json:"push_log" yaml:"push_log"`
	SignalEmit  SideEffectAction `json:"signal_emit" yaml:"signal_emit"`
}

// DefaultSideEffectPolicy returns the safe default policy for a given profile.
func DefaultSideEffectPolicy(p ExecutionProfile) SideEffectPolicy {
	switch p {
	case ProfileLegacy:
		return SideEffectPolicy{
			HTTPRequest: SideEffectAllow,
			CallFunc:    SideEffectAllow,
			PushLog:     SideEffectAllow,
			SignalEmit:  SideEffectDeny,
		}
	case ProfileDetect:
		return SideEffectPolicy{
			HTTPRequest: SideEffectDeny,
			CallFunc:    SideEffectDeny,
			PushLog:     SideEffectDeny,
			SignalEmit:  SideEffectAllow,
		}
	case ProfileJudge:
		return SideEffectPolicy{
			HTTPRequest: SideEffectDeny,
			CallFunc:    SideEffectDeny,
			PushLog:     SideEffectDeny,
			SignalEmit:  SideEffectDeny,
		}
	case ProfileReplay, ProfileShadow:
		return SideEffectPolicy{
			HTTPRequest: SideEffectRecord,
			CallFunc:    SideEffectRecord,
			PushLog:     SideEffectRecord,
			SignalEmit:  SideEffectRecord,
		}
	default:
		return SideEffectPolicy{
			HTTPRequest: SideEffectDeny,
			CallFunc:    SideEffectDeny,
			PushLog:     SideEffectDeny,
			SignalEmit:  SideEffectDeny,
		}
	}
}

// Clock provides wall or virtual time to keep replay and unit tests 100% deterministic.
type Clock interface {
	Now() time.Time
}

// RealClock delegates to time.Now().
type RealClock struct{}

func (RealClock) Now() time.Time { return time.Now() }

// VirtualClock is a thread-safe deterministic clock for replay and testing.
type VirtualClock struct {
	mu  sync.RWMutex
	now time.Time
}

// NewVirtualClock returns a VirtualClock initialized to t.
func NewVirtualClock(t time.Time) *VirtualClock {
	return &VirtualClock{now: t.UTC()}
}

func (c *VirtualClock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.now
}

// Set sets the virtual clock to t.
func (c *VirtualClock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t.UTC()
	c.mu.Unlock()
}

// Advance moves the virtual clock forward by d.
func (c *VirtualClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// TimeWindow represents the logical [StartMS, EndMS] window for an execution.
type TimeWindow struct {
	StartMS int64 `json:"start_ms"`
	EndMS   int64 `json:"end_ms"`
}

// Context carries immutable per-execution identity, versioning, clock, and input payload.
type Context struct {
	WorkspaceUUID    string           `json:"workspace_uuid"`
	Mode             string           `json:"mode,omitempty"`
	RuleID           string           `json:"rule_id"`
	RuleVersion      uint64           `json:"rule_version"`
	StateEpoch       uint64           `json:"state_epoch"`
	TenantEpoch      uint64           `json:"tenant_epoch"`
	PartitionKey     string           `json:"partition_key"`
	ExecutionID      string           `json:"execution_id"`
	DedupKey         string           `json:"dedup_key"`
	Profile          ExecutionProfile `json:"profile"`
	SideEffectPolicy SideEffectPolicy `json:"side_effect_policy"`
	Window           TimeWindow       `json:"window"`
	WatermarkMS      int64            `json:"watermark_ms"`
	EntityType       string           `json:"entity_type,omitempty"`
	EntityID         string           `json:"entity_id,omitempty"`
	PeerGroups       []string         `json:"peer_groups,omitempty"`
	EventID          string           `json:"event_id,omitempty"`
	EventTimeMS      int64            `json:"event_time_ms,omitempty"`
	Input            map[string]any   `json:"input,omitempty"`
	Clock            Clock            `json:"-"`
}

// Now returns the execution's current time from Clock, falling back to time.Now().
func (c *Context) Now() time.Time {
	if c != nil && c.Clock != nil {
		return c.Clock.Now()
	}
	return time.Now()
}

// NowMS returns the execution's current Unix millisecond timestamp.
func (c *Context) NowMS() int64 {
	return c.Now().UnixMilli()
}

// EffectiveEventTimeMS returns EventTimeMS when set, else NowMS().
func (c *Context) EffectiveEventTimeMS() int64 {
	if c != nil && c.EventTimeMS > 0 {
		return c.EventTimeMS
	}
	return c.NowMS()
}

// Namespace returns the canonical rule namespace identifier.
func (c *Context) Namespace() string {
	if c == nil || c.RuleID == "" {
		return "rule:default"
	}
	return fmt.Sprintf("rule:%s", c.RuleID)
}

// Clone returns a deep copy of Context (preserving the Clock reference).
func (c *Context) Clone() *Context {
	if c == nil {
		return nil
	}
	cp := *c
	if c.PeerGroups != nil {
		cp.PeerGroups = append([]string(nil), c.PeerGroups...)
	}
	if c.Input != nil {
		cp.Input = cloneAnyMap(c.Input, 0)
	}
	return &cp
}

func cloneAnyMap(src map[string]any, depth int) map[string]any {
	if src == nil {
		return nil
	}
	if depth >= 64 {
		return map[string]any{}
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = cloneAnyVal(v, depth+1)
	}
	return dst
}

func cloneAnyVal(v any, depth int) any {
	if depth >= 64 {
		return nil
	}
	switch tv := v.(type) {
	case map[string]any:
		return cloneAnyMap(tv, depth)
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

// ToMap converts execution context into a Platypus-compatible map[string]any for exec_context().
func (c *Context) ToMap() map[string]any {
	if c == nil {
		return map[string]any{}
	}
	inputCopy := make(map[string]any, len(c.Input))
	for k, v := range c.Input {
		inputCopy[k] = v
	}
	peerCopy := make([]any, len(c.PeerGroups))
	for i, g := range c.PeerGroups {
		peerCopy[i] = g
	}
	return map[string]any{
		"workspace_uuid": c.WorkspaceUUID,
		"mode":           c.Mode,
		"rule_id":        c.RuleID,
		"rule_version":   int64(c.RuleVersion),
		"state_epoch":    int64(c.StateEpoch),
		"tenant_epoch":   int64(c.TenantEpoch),
		"partition_key":  c.PartitionKey,
		"execution_id":   c.ExecutionID,
		"profile":        string(c.Profile),
		"now_ms":         c.NowMS(),
		"watermark_ms":   c.WatermarkMS,
		"window": map[string]any{
			"start_ms": c.Window.StartMS,
			"end_ms":   c.Window.EndMS,
		},
		"entity_type":   c.EntityType,
		"entity_id":     c.EntityID,
		"peer_groups":   peerCopy,
		"event_id":      c.EventID,
		"event_time_ms": c.EffectiveEventTimeMS(),
		"input":         inputCopy,
	}
}
