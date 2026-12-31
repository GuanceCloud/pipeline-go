// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package eventtap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/contract"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/session"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPreFilterOperatorsAndBounds(t *testing.T) {
	assert.True(t, IsValidSource(SourceLog))
	assert.True(t, IsValidSource(SourceTrace))
	assert.True(t, IsValidSource(SourceRUM))
	assert.True(t, IsValidSource(SourceSecurity))
	assert.True(t, IsValidSource(SourceDeploy))
	assert.True(t, IsValidSource(SourceAgent))
	assert.True(t, IsValidSource(SourceSignal))
	assert.False(t, IsValidSource("unknown"))

	pf := PreFilter{
		Workspaces:  []string{"ws-prod"},
		Sources:     []string{SourceLog, SourceSecurity},
		EntityTypes: []string{"user"},
		TagEquals: map[string]string{
			"env": "prod",
		},
		FieldEquals: map[string]any{
			"status": 500,
			"ok":     false,
		},
		Conditions: []Predicate{
			{Target: TargetTag, Key: "service", Op: OpPrefix, Value: "auth-"},
			{Target: TargetTag, Key: "host", Op: OpSuffix, Value: ".internal"},
			{Target: TargetField, Key: "message", Op: OpContains, Value: "permission denied"},
			{Target: TargetTag, Key: "region", Op: OpIn, Values: []any{"cn-hz", "us-east"}},
			{Target: TargetTag, Key: "tier", Op: OpNotIn, Values: []any{"canary", "dev"}},
			{Target: TargetField, Key: "trace_id", Op: OpExists, Value: true},
			{Target: TargetField, Key: "debug_flag", Op: OpExists, Value: false},
			{Target: TargetField, Key: "latency_ms", Op: OpGT, Value: 100},
			{Target: TargetField, Key: "retries", Op: OpGTE, Value: 3},
			{Target: TargetField, Key: "score", Op: OpLT, Value: 99.5},
			{Target: TargetTag, Key: "priority", Op: OpLTE, Value: 2}, // numeric string in Tag
			{Target: TargetField, Key: "action", Op: OpNeq, Value: "healthcheck"},
			{Target: TargetMeta, Key: "entity_id", Op: OpPrefix, Value: "usr_"},
			{Target: TargetField, Key: "path", Op: OpRegex, Value: `^/api/v[12]/admin/[a-z]+$`},
		},
		MaxRegexInputBytes: 64,
	}

	cf, err := pf.Compile()
	require.NoError(t, err)

	base := Event{
		EventID:       "evt-1",
		WorkspaceUUID: "ws-prod",
		Source:        SourceSecurity,
		EntityType:    "user",
		EntityID:      "usr_alice",
		Tags: map[string]string{
			"env":      "prod",
			"service":  "auth-gateway",
			"host":     "node01.internal",
			"region":   "cn-hz",
			"tier":     "stable",
			"priority": "2",
		},
		Fields: map[string]any{
			"status":     json.Number("500"),
			"ok":         false,
			"message":    "sudo: permission denied for root",
			"trace_id":   "tr-999",
			"latency_ms": int64(250),
			"retries":    3,
			"score":      88.25,
			"action":     "login",
			"path":       "/api/v2/admin/users",
		},
	}

	assert.True(t, cf.Match(base))

	// Each failing predicate must reject the event.
	negCases := []struct {
		name   string
		mutate func(*Event)
	}{
		{"wrong_workspace", func(e *Event) { e.WorkspaceUUID = "ws-other" }},
		{"wrong_source", func(e *Event) { e.Source = SourceRUM }},
		{"wrong_entity_type", func(e *Event) { e.EntityType = "host" }},
		{"wrong_tag_eq", func(e *Event) { e.Tags["env"] = "staging" }},
		{"wrong_field_eq", func(e *Event) { e.Fields["status"] = 200 }},
		{"wrong_prefix", func(e *Event) { e.Tags["service"] = "billing-api" }},
		{"wrong_suffix", func(e *Event) { e.Tags["host"] = "node01.external" }},
		{"wrong_contains", func(e *Event) { e.Fields["message"] = "login succeeded" }},
		{"wrong_in", func(e *Event) { e.Tags["region"] = "eu-west" }},
		{"wrong_not_in", func(e *Event) { e.Tags["tier"] = "canary" }},
		{"missing_exists", func(e *Event) { delete(e.Fields, "trace_id") }},
		{"unexpected_exists_false", func(e *Event) { e.Fields["debug_flag"] = true }},
		{"gt_boundary", func(e *Event) { e.Fields["latency_ms"] = 100 }},
		{"gte_below", func(e *Event) { e.Fields["retries"] = 2 }},
		{"lt_boundary", func(e *Event) { e.Fields["score"] = 99.5 }},
		{"lte_above", func(e *Event) { e.Tags["priority"] = "3" }},
		{"neq_violated", func(e *Event) { e.Fields["action"] = "healthcheck" }},
		{"meta_mismatch", func(e *Event) { e.EntityID = "svc_worker" }},
		{"regex_mismatch", func(e *Event) { e.Fields["path"] = "/api/v3/public/ping" }},
		{"regex_input_exceeds_cap", func(e *Event) {
			e.Fields["path"] = "/api/v2/admin/" + strings.Repeat("a", 64)
		}},
	}
	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			ev := base.Clone()
			tc.mutate(&ev)
			assert.False(t, cf.Match(ev))
		})
	}

	// Compile-time validation errors.
	_, err = (PreFilter{MaxRegexInputBytes: HardMaxRegexInputBytes + 1}).Compile()
	require.Error(t, err)

	_, err = (PreFilter{Conditions: []Predicate{{Key: "k", Op: OpRegex, Value: "[unclosed"}}}).Compile()
	require.Error(t, err)

	_, err = (PreFilter{Conditions: []Predicate{{Key: "k", Op: OpRegex, Value: strings.Repeat("a", MaxRegexPatternBytes+1)}}}).Compile()
	require.Error(t, err)

	_, err = (PreFilter{Conditions: []Predicate{{Key: "k", Op: OpGT, Value: "not-a-num"}}}).Compile()
	require.Error(t, err)

	_, err = (PreFilter{Conditions: []Predicate{{Key: "k", Op: "bogus", Value: "x"}}}).Compile()
	require.Error(t, err)

	_, err = (PreFilter{Conditions: []Predicate{{Target: "invalid", Key: "k", Op: OpEq, Value: "x"}}}).Compile()
	require.Error(t, err)
}

func TestRouterMultiRuleFanOutAndWildcards(t *testing.T) {
	r := NewRouter()

	require.NoError(t, r.Register(Subscription{
		ID:            "sub-exact-1",
		WorkspaceUUID: "ws-1",
		Filter: PreFilter{
			Sources:   []string{SourceLog, SourceSecurity},
			TagEquals: map[string]string{"env": "prod"},
		},
	}))
	require.NoError(t, r.Register(Subscription{
		ID:            "sub-exact-2",
		WorkspaceUUID: "ws-1",
		Filter: PreFilter{
			Sources: []string{SourceSecurity},
			Conditions: []Predicate{
				{Target: TargetField, Key: "severity", Op: OpGTE, Value: 7},
			},
		},
	}))
	require.NoError(t, r.Register(Subscription{
		ID:            "sub-ws-wild-src",
		WorkspaceUUID: "ws-1",
		Filter: PreFilter{
			TagEquals: map[string]string{"audit": "true"},
		},
	}))
	require.NoError(t, r.Register(Subscription{
		ID: "sub-src-wild-ws",
		Filter: PreFilter{
			Sources: []string{SourceDeploy},
		},
	}))
	require.NoError(t, r.Register(Subscription{
		ID: "sub-global",
		Filter: PreFilter{
			TagEquals: map[string]string{"emergency": "1"},
		},
	}))
	assert.Equal(t, 5, r.Len())

	// Workspace mismatch between Subscription.WorkspaceUUID and Filter.Workspaces fails fast.
	err := r.Register(Subscription{
		ID:            "sub-bad-ws",
		WorkspaceUUID: "ws-1",
		Filter:        PreFilter{Workspaces: []string{"ws-2"}},
	})
	require.Error(t, err)

	// Fan-out event matching exact-1, exact-2, and ws-wild-src (3 distinct subscriptions).
	ev := Event{
		EventID:       "e-fanout",
		WorkspaceUUID: "ws-1",
		Source:        SourceSecurity,
		Tags:          map[string]string{"env": "prod", "audit": "true"},
		Fields:        map[string]any{"severity": 9},
	}
	matches := r.Match(ev)
	require.Len(t, matches, 3)
	ids := []string{matches[0].Subscription.ID, matches[1].Subscription.ID, matches[2].Subscription.ID}
	assert.Equal(t, []string{"sub-exact-1", "sub-exact-2", "sub-ws-wild-src"}, ids)

	// Deploy event in another workspace matches only sub-src-wild-ws.
	deployMatches := r.Match(Event{WorkspaceUUID: "ws-99", Source: SourceDeploy})
	require.Len(t, deployMatches, 1)
	assert.Equal(t, "sub-src-wild-ws", deployMatches[0].Subscription.ID)

	// Emergency global match.
	globalMatches := r.Match(Event{WorkspaceUUID: "ws-99", Source: SourceRUM, Tags: map[string]string{"emergency": "1"}})
	require.Len(t, globalMatches, 1)
	assert.Equal(t, "sub-global", globalMatches[0].Subscription.ID)

	// Non-matching event returns empty.
	assert.Empty(t, r.Match(Event{WorkspaceUUID: "ws-unknown", Source: SourceTrace}))

	// Unregister & Get & List.
	assert.True(t, r.Unregister("sub-global"))
	assert.False(t, r.Unregister("sub-global"))
	_, ok := r.Get("sub-global")
	assert.False(t, ok)
	assert.Equal(t, 4, len(r.List()))

	// Zero-allocation fast path when only exact (ws, source) rules are registered.
	exactRouter := NewRouter()
	require.NoError(t, exactRouter.Register(Subscription{
		ID:            "only-exact",
		WorkspaceUUID: "ws-a",
		Filter:        PreFilter{Sources: []string{SourceSecurity}},
	}))
	missEv := Event{WorkspaceUUID: "ws-other", Source: SourceLog}
	allocs := testing.AllocsPerRun(100, func() {
		if m := exactRouter.Match(missEv); len(m) != 0 {
			t.Fatal("unexpected match")
		}
	})
	assert.Equal(t, float64(0), allocs, "non-matching event on indexed router should allocate 0 bytes")
}

// TestPreFilterSelectivity_1000EventsOnly5Match verifies that out of 1000 events
// where only 5 satisfy the PreFilter, the Platypus VM executes strictly 5 times.
func TestPreFilterSelectivity_1000EventsOnly5Match(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC))
	store := state.NewMemoryStore(state.WithClock(clk))
	cache := arbiter.NewProgramCache(16)

	var callbackExecs atomic.Int64
	disp, err := NewDispatcher(DispatcherConfig{
		Store:              store,
		ProgramCache:       cache,
		Clock:              clk,
		WorkerCount:        2,
		QueueCapacity:      64,
		BackpressurePolicy: BackpressureBlock,
		AllowedLatenessMS:  60_000,
		OnResult: func(r DispatchResult) {
			if r.Err == nil {
				callbackExecs.Add(1)
			}
		},
	})
	require.NoError(t, err)

	sub := Subscription{
		ID:            "sub-selective",
		WorkspaceUUID: "ws-sel",
		RuleID:        "rule_selective",
		Script: `
cur = state_get("vm_runs")
cnt = 0
if cur["exists"] {
	cnt = cur["value"]
}
state_put("vm_runs", cnt + 1)
`,
		Filter: PreFilter{
			Sources:   []string{SourceSecurity},
			TagEquals: map[string]string{"env": "prod"},
			Conditions: []Predicate{
				{Target: TargetField, Key: "risk_delta", Op: OpGTE, Value: 80},
				{Target: TargetField, Key: "action", Op: OpPrefix, Value: "priv_"},
			},
		},
	}
	require.NoError(t, disp.RegisterSubscription(sub))
	disp.Start(ctx)

	baseTS := clk.Now().UnixMilli()
	matchingIndices := map[int]bool{17: true, 123: true, 456: true, 789: true, 999: true}

	for i := 0; i < 1000; i++ {
		ev := Event{
			EventID:       fmt.Sprintf("evt-%04d", i),
			WorkspaceUUID: "ws-sel",
			Source:        SourceLog,
			EventTimeMS:   baseTS + int64(i),
			EntityID:      "user-1",
			EntityType:    "user",
			Tags:          map[string]string{"env": "dev"},
			Fields:        map[string]any{"risk_delta": 10, "action": "read_doc"},
		}
		if i%3 == 0 {
			ev.Source = SourceSecurity
			ev.Tags["env"] = "prod"
			ev.Fields["risk_delta"] = 50 // still below 80
		}
		if matchingIndices[i] {
			ev.Source = SourceSecurity
			ev.Tags["env"] = "prod"
			ev.Fields["risk_delta"] = 95
			ev.Fields["action"] = "priv_escalate"
		}
		_, serr := disp.Submit(ctx, ev)
		require.NoError(t, serr)
	}

	disp.Close()

	st := disp.Stats()
	assert.Equal(t, uint64(1000), st.Received)
	assert.Equal(t, uint64(995), st.FilteredOut)
	assert.Equal(t, uint64(5), st.Matched)
	assert.Equal(t, uint64(5), st.Executed)
	assert.Equal(t, uint64(0), st.Failed)
	assert.Equal(t, int64(5), callbackExecs.Load())

	// ProgramCache proves VM compiled once (1 miss) and hit 4 times = exactly 5 VM invocations.
	cacheStats := cache.Stats()
	assert.Equal(t, uint64(1), cacheStats.Misses)
	assert.Equal(t, uint64(4), cacheStats.Hits)

	// Persistent StateStore confirms script body ran strictly 5 times.
	part := PartitionKeyFor(Event{WorkspaceUUID: "ws-sel"}, sub)
	rec, err := store.Get(ctx, part, "rule:rule_selective", "vm_runs", clk.Now().UnixMilli())
	require.NoError(t, err)
	val, err := session.DecodeStateValue(rec)
	require.NoError(t, err)
	assert.Equal(t, int64(5), val)
}

func TestEventDeduplicatorLRUAndTTL(t *testing.T) {
	clk := execctx.NewVirtualClock(time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC))
	d := NewEventDeduplicator(DedupConfig{
		Capacity: 3,
		TTL:      10 * time.Second,
		Clock:    clk,
	})

	// Empty key is never deduplicated.
	assert.False(t, d.Seen("", 0))
	assert.False(t, d.Seen("", 0))

	// Insert a, b, c.
	assert.False(t, d.Seen("a", 0))
	assert.False(t, d.Seen("b", 0))
	assert.False(t, d.Seen("c", 0))
	assert.Equal(t, 3, d.Len())

	// Redelivery of "a" is duplicate and promotes "a" to MRU.
	assert.True(t, d.Seen("a", 0))

	// Inserting "d" evicts LRU ("b").
	assert.False(t, d.Seen("d", 0))
	assert.Equal(t, 3, d.Len())
	assert.False(t, d.Contains("b", 0))
	assert.True(t, d.Contains("a", 0))
	assert.True(t, d.Contains("c", 0))
	assert.True(t, d.Contains("d", 0))

	// Advance clock past TTL -> previously seen "a" expires and is accepted as fresh.
	clk.Advance(11 * time.Second)
	assert.False(t, d.Contains("a", 0))
	assert.Equal(t, 3, d.PurgeExpired(0))
	assert.Equal(t, 0, d.Len())
	assert.False(t, d.Seen("a", 0))

	// Remove works cleanly for rollback.
	assert.True(t, d.Remove("a"))
	assert.False(t, d.Contains("a", 0))

	stats := d.Stats()
	assert.Equal(t, uint64(1), stats.Hits)
	assert.Equal(t, uint64(1), stats.Evictions)
	assert.Equal(t, uint64(3), stats.Expired)
}

func TestDispatcherDedupAndLateDataAndResumableCheckpoint(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC))
	store := state.NewMemoryStore(state.WithClock(clk))

	disp, err := NewDispatcher(DispatcherConfig{
		Store:             store,
		Clock:             clk,
		WorkerCount:       1,
		QueueCapacity:     32,
		AllowedLatenessMS: 5_000, // 5s lateness tolerance
		DedupCapacity:     1000,
		DedupTTL:          5 * time.Minute,
	})
	require.NoError(t, err)

	sub := Subscription{
		ID:            "sub-wm",
		WorkspaceUUID: "ws-wm",
		RuleID:        "rule_wm",
		Script: `
cur = state_get("count")
n = 0
if cur["exists"] {
	n = cur["value"]
}
state_put("count", n + 1)
`,
		Filter: PreFilter{Sources: []string{SourceLog}},
	}
	require.NoError(t, disp.RegisterSubscription(sub))

	base := clk.Now().UnixMilli()

	// 1. On-time event at T+10s -> advances watermark to base+10_000 and cursor "off-10".
	res1, err := disp.ProcessSync(ctx, Event{
		EventID: "e1", WorkspaceUUID: "ws-wm", Source: SourceLog,
		EventTimeMS: base + 10_000, Cursor: "off-10",
	})
	require.NoError(t, err)
	require.Len(t, res1, 1)
	assert.Equal(t, LatenessOnTime, res1[0].Lateness)

	// 2. Duplicate redelivery of e1 -> dropped by EventDeduplicator, VM does NOT run.
	resDup, err := disp.ProcessSync(ctx, Event{
		EventID: "e1", WorkspaceUUID: "ws-wm", Source: SourceLog,
		EventTimeMS: base + 10_000, Cursor: "off-10",
	})
	require.NoError(t, err)
	assert.Empty(t, resDup)

	// 3. Late-accepted event at T+6s (4s behind watermark, <= 5s AllowedLatenessMS) -> executes without rewinding cursor!
	resLateOK, err := disp.ProcessSync(ctx, Event{
		EventID: "e2-late-ok", WorkspaceUUID: "ws-wm", Source: SourceLog,
		EventTimeMS: base + 6_000, Cursor: "off-06",
	})
	require.NoError(t, err)
	require.Len(t, resLateOK, 1)
	assert.Equal(t, LatenessLateAccepted, resLateOK[0].Lateness)

	// 4. Late-dropped event at T+4s (6s behind watermark, > 5s AllowedLatenessMS) -> dropped without running VM!
	resLateDrop, err := disp.ProcessSync(ctx, Event{
		EventID: "e3-late-drop", WorkspaceUUID: "ws-wm", Source: SourceLog,
		EventTimeMS: base + 4_000, Cursor: "off-04",
	})
	require.NoError(t, err)
	assert.Empty(t, resLateDrop)

	// Check committed checkpoint preserved "off-10" and watermark base+10_000 (not rewound by off-06!).
	part := PartitionKeyFor(Event{WorkspaceUUID: "ws-wm"}, sub)
	cp, ok := disp.Watermark().Checkpoint(part.HashTag())
	require.True(t, ok)
	assert.Equal(t, base+10_000, cp.WatermarkMS)
	assert.Equal(t, base+10_000, cp.CommittedWatermarkMS)
	assert.Equal(t, "off-10", cp.CommittedCursor)
	assert.Equal(t, uint64(1), cp.OnTimeCount)
	assert.Equal(t, uint64(1), cp.LateAcceptedCount)
	assert.Equal(t, uint64(1), cp.LateDroppedCount)

	st := disp.Stats()
	assert.Equal(t, uint64(2), st.Executed)
	assert.Equal(t, uint64(1), st.DedupDropped)
	assert.Equal(t, uint64(1), st.LateAccepted)
	assert.Equal(t, uint64(1), st.LateDropped)

	// 5. Simulate restart: fresh Dispatcher resumes from saved checkpoint!
	disp2, err := NewDispatcher(DispatcherConfig{
		Store:             store,
		Clock:             clk,
		AllowedLatenessMS: 5_000,
	})
	require.NoError(t, err)
	require.NoError(t, disp2.RegisterSubscription(sub))
	disp2.RestoreCheckpoint(part, cp.CommittedWatermarkMS, cp.CommittedCursor)

	// Event older than restored watermark - 5s is immediately late_dropped on the new instance.
	resOld, err := disp2.ProcessSync(ctx, Event{
		EventID: "e4-after-restart-too-old", WorkspaceUUID: "ws-wm", Source: SourceLog,
		EventTimeMS: base + 3_000, Cursor: "off-03",
	})
	require.NoError(t, err)
	assert.Empty(t, resOld)
	assert.Equal(t, uint64(1), disp2.Stats().LateDropped)

	// On-time event after restart advances checkpoint to base+15_000 / "off-15" and increments persisted count to 3.
	resNew, err := disp2.ProcessSync(ctx, Event{
		EventID: "e5-after-restart-ok", WorkspaceUUID: "ws-wm", Source: SourceLog,
		EventTimeMS: base + 15_000, Cursor: "off-15",
	})
	require.NoError(t, err)
	require.Len(t, resNew, 1)
	assert.Equal(t, LatenessOnTime, resNew[0].Lateness)

	cp2, ok := disp2.Watermark().Checkpoint(part.HashTag())
	require.True(t, ok)
	assert.Equal(t, base+15_000, cp2.CommittedWatermarkMS)
	assert.Equal(t, "off-15", cp2.CommittedCursor)

	rec, err := store.Get(ctx, part, "rule:rule_wm", "count", clk.Now().UnixMilli())
	require.NoError(t, err)
	val, err := session.DecodeStateValue(rec)
	require.NoError(t, err)
	assert.Equal(t, int64(3), val)
}

type barrierResolver struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *barrierResolver) Resolve(ctx context.Context, _, _, _ string) (*EntityProfile, error) {
	b.once.Do(func() {
		close(b.entered)
		select {
		case <-b.release:
		case <-ctx.Done():
		}
	})
	return nil, nil
}

func TestBoundedBackpressurePoliciesUnderSlowConsumer(t *testing.T) {
	clk := execctx.NewVirtualClock(time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC))
	baseTS := clk.Now().UnixMilli()

	makeSub := func() Subscription {
		return Subscription{
			ID:            "sub-bp",
			WorkspaceUUID: "ws-bp",
			RuleID:        "rule_bp",
			Script: `
ec = exec_context()
state_put("seen", ec["event_id"])
`,
			Filter: PreFilter{Sources: []string{SourceLog}},
		}
	}

	t.Run("drop_policy_and_dedup_rollback", func(t *testing.T) {
		ctx := context.Background()
		barrier := &barrierResolver{entered: make(chan struct{}), release: make(chan struct{})}
		disp, err := NewDispatcher(DispatcherConfig{
			Clock:              clk,
			EntityResolver:     barrier,
			WorkerCount:        1,
			QueueCapacity:      2,
			BackpressurePolicy: BackpressureDrop,
		})
		require.NoError(t, err)
		require.NoError(t, disp.RegisterSubscription(makeSub()))
		disp.Start(ctx)

		// Event 1 enters worker and blocks inside barrierResolver.
		_, err = disp.Submit(ctx, Event{EventID: "bp-1", WorkspaceUUID: "ws-bp", Source: SourceLog, EntityID: "u1", EventTimeMS: baseTS + 1})
		require.NoError(t, err)
		<-barrier.entered

		// Events 2 and 3 fill QueueCapacity=2.
		r2, err := disp.Submit(ctx, Event{EventID: "bp-2", WorkspaceUUID: "ws-bp", Source: SourceLog, EntityID: "u1", EventTimeMS: baseTS + 2})
		require.NoError(t, err)
		assert.Equal(t, 1, r2.Accepted)
		r3, err := disp.Submit(ctx, Event{EventID: "bp-3", WorkspaceUUID: "ws-bp", Source: SourceLog, EntityID: "u1", EventTimeMS: baseTS + 3})
		require.NoError(t, err)
		assert.Equal(t, 1, r3.Accepted)

		// Event 4 overflows -> BackpressureDrop returns err==nil and drops without polluting dedup or watermark!
		r4, err := disp.Submit(ctx, Event{EventID: "bp-4", WorkspaceUUID: "ws-bp", Source: SourceLog, EntityID: "u1", EventTimeMS: baseTS + 999999})
		require.NoError(t, err)
		assert.Equal(t, 1, r4.BackpressureDropped)
		assert.Equal(t, 0, r4.Accepted)
		assert.Equal(t, uint64(1), disp.Stats().BackpressureDropped)

		// Release consumer so queue drains.
		close(barrier.release)
		require.Eventually(t, func() bool {
			return disp.Stats().Executed == 3
		}, 3*time.Second, 5*time.Millisecond)

		// Watermark was NOT prematurely jumped by dropped bp-4 (remains baseTS+3).
		part := PartitionKeyFor(Event{WorkspaceUUID: "ws-bp"}, makeSub())
		cp, ok := disp.Watermark().Checkpoint(part.HashTag())
		require.True(t, ok)
		assert.Equal(t, baseTS+3, cp.WatermarkMS)

		// Retrying bp-4 after drain succeeds because its dedup claim was rolled back!
		r4Retry, err := disp.Submit(ctx, Event{EventID: "bp-4", WorkspaceUUID: "ws-bp", Source: SourceLog, EntityID: "u1", EventTimeMS: baseTS + 4})
		require.NoError(t, err)
		assert.Equal(t, 1, r4Retry.Accepted)

		disp.Close()
		st := disp.Stats()
		assert.Equal(t, uint64(4), st.Executed)
		assert.Equal(t, uint64(1), st.BackpressureDropped)
		assert.Equal(t, uint64(0), st.DedupDropped)
	})

	t.Run("reject_policy_returns_ErrQueueFull", func(t *testing.T) {
		ctx := context.Background()
		barrier := &barrierResolver{entered: make(chan struct{}), release: make(chan struct{})}
		disp, err := NewDispatcher(DispatcherConfig{
			Clock:              clk,
			EntityResolver:     barrier,
			WorkerCount:        1,
			QueueCapacity:      1,
			BackpressurePolicy: BackpressureReject,
		})
		require.NoError(t, err)
		require.NoError(t, disp.RegisterSubscription(makeSub()))
		disp.Start(ctx)

		_, err = disp.Submit(ctx, Event{EventID: "rj-1", WorkspaceUUID: "ws-bp", Source: SourceLog, EntityID: "u1", EventTimeMS: baseTS + 1})
		require.NoError(t, err)
		<-barrier.entered

		_, err = disp.Submit(ctx, Event{EventID: "rj-2", WorkspaceUUID: "ws-bp", Source: SourceLog, EntityID: "u1", EventTimeMS: baseTS + 2})
		require.NoError(t, err)

		r3, err := disp.Submit(ctx, Event{EventID: "rj-3", WorkspaceUUID: "ws-bp", Source: SourceLog, EntityID: "u1", EventTimeMS: baseTS + 3})
		require.ErrorIs(t, err, ErrQueueFull)
		assert.Equal(t, 1, r3.BackpressureDropped)
		assert.Equal(t, uint64(1), disp.Stats().BackpressureDropped)

		close(barrier.release)
		disp.Close()
		assert.Equal(t, uint64(2), disp.Stats().Executed)
	})

	t.Run("block_policy_timeout_and_unblock", func(t *testing.T) {
		ctx := context.Background()
		barrier := &barrierResolver{entered: make(chan struct{}), release: make(chan struct{})}
		disp, err := NewDispatcher(DispatcherConfig{
			Clock:              clk,
			EntityResolver:     barrier,
			WorkerCount:        1,
			QueueCapacity:      1,
			BackpressurePolicy: BackpressureBlock,
			EnqueueTimeout:     40 * time.Millisecond,
		})
		require.NoError(t, err)
		require.NoError(t, disp.RegisterSubscription(makeSub()))
		disp.Start(ctx)

		_, err = disp.Submit(ctx, Event{EventID: "bl-1", WorkspaceUUID: "ws-bp", Source: SourceLog, EntityID: "u1", EventTimeMS: baseTS + 1})
		require.NoError(t, err)
		<-barrier.entered

		_, err = disp.Submit(ctx, Event{EventID: "bl-2", WorkspaceUUID: "ws-bp", Source: SourceLog, EntityID: "u1", EventTimeMS: baseTS + 2})
		require.NoError(t, err)

		// Blocked enqueue times out while consumer is stuck.
		_, err = disp.Submit(ctx, Event{EventID: "bl-timeout", WorkspaceUUID: "ws-bp", Source: SourceLog, EntityID: "u1", EventTimeMS: baseTS + 3})
		require.ErrorIs(t, err, ErrQueueFull)
		assert.Equal(t, uint64(1), disp.Stats().BackpressureDropped)

		// Start another blocking Submit that succeeds once consumer unblocks.
		doneCh := make(chan error, 1)
		go func() {
			_, serr := disp.Submit(ctx, Event{EventID: "bl-ok", WorkspaceUUID: "ws-bp", Source: SourceLog, EntityID: "u1", EventTimeMS: baseTS + 4})
			doneCh <- serr
		}()
		time.Sleep(10 * time.Millisecond)
		close(barrier.release)
		require.NoError(t, <-doneCh)

		disp.Close()
		assert.Equal(t, uint64(3), disp.Stats().Executed)
		assert.Equal(t, uint64(0), disp.Stats().Failed)
	})

	t.Run("shutdown_cancels_inflight_and_discards", func(t *testing.T) {
		clk2 := execctx.NewVirtualClock(time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC))
		store := state.NewMemoryStore(state.WithClock(clk2))
		entered := make(chan struct{})
		disp, err := NewDispatcher(DispatcherConfig{
			Store:       store,
			Clock:       clk2,
			WorkerCount: 1,
			EntityResolver: &barrierResolver{
				entered: entered,
				release: make(chan struct{}), // never closed; must unblock on ctx cancel!
			},
		})
		require.NoError(t, err)
		require.NoError(t, disp.RegisterSubscription(Subscription{
			ID:            "sub-sd",
			WorkspaceUUID: "ws-sd",
			RuleID:        "rule_sd",
			Script:        `state_put("k", "v")`,
			Filter:        PreFilter{Sources: []string{SourceLog}},
		}))
		disp.Start(context.Background())

		_, err = disp.Submit(context.Background(), Event{
			EventID: "sd-1", WorkspaceUUID: "ws-sd", Source: SourceLog, EntityID: "u1", EventTimeMS: clk2.Now().UnixMilli(),
		})
		require.NoError(t, err)
		<-entered

		sdCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		err = disp.Shutdown(sdCtx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, uint64(1), disp.Stats().Failed)
		assert.Equal(t, uint64(0), disp.Stats().Executed)
	})

	t.Run("concurrent_enqueue_and_close_queue_race_safe", func(t *testing.T) {
		q := NewBackpressureQueue[int](QueueConfig{
			Capacity:       4,
			Policy:         BackpressureBlock,
			EnqueueTimeout: 200 * time.Millisecond,
		})
		var wg sync.WaitGroup
		for p := 0; p < 8; p++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := 0; i < 50; i++ {
					_, _ = q.Enqueue(context.Background(), id*100+i)
				}
			}(p)
		}
		time.Sleep(5 * time.Millisecond)
		q.Close()
		wg.Wait()
		assert.True(t, q.Closed())
		_, err := q.Enqueue(context.Background(), 999)
		assert.ErrorIs(t, err, ErrQueueClosed)
	})
}

// TestIDKVEntityEnrichmentAndMultiEventRiskEscalation verifies MemoryEntityResolver and
// StateStoreEntityResolver (backed by both MemoryStore and RedisStore) feeding exec_context()
// + state_put + win_sum + signal_emit multi-event risk escalation with atomic cooldown.
func TestIDKVEntityEnrichmentAndMultiEventRiskEscalation(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC))

	// 1. Unit-test BuildExecContext directly.
	sampleEv := Event{
		EventID:       "evt-ctx-1",
		WorkspaceUUID: "ws-idkv",
		Source:        SourceSecurity,
		EventTimeMS:   clk.Now().UnixMilli(),
		IngestTimeMS:  clk.Now().UnixMilli() + 25,
		EntityType:    "user",
		EntityID:      "alice",
		Tags:          map[string]string{"env": "prod", "src_ip": "10.0.0.9"},
		Fields:        map[string]any{"bytes_out": 4096, "risk_delta": 30.0},
	}
	sampleProfile := &EntityProfile{
		EntityID:   "alice",
		EntityType: "user",
		PeerGroups: []string{"dept:finance", "tier:privileged"},
		RiskScore:  45.0,
		Attributes: map[string]any{"clearance": "high", "mfa_enabled": false, "tenure_days": 120},
	}
	ec := BuildExecContext(sampleEv, Subscription{ID: "sub-ctx", RuleID: "rule_ctx"}, sampleProfile, clk)
	assert.Equal(t, execctx.ProfileDetect, ec.Profile)
	assert.Equal(t, "alice", ec.EntityID)
	assert.Equal(t, "user", ec.EntityType)
	assert.Equal(t, []string{"dept:finance", "tier:privileged"}, ec.PeerGroups)
	assert.Equal(t, "evt-ctx-1", ec.EventID)
	assert.Equal(t, clk.Now().UnixMilli(), ec.EventTimeMS)
	assert.Equal(t, 45.0, ec.Input["entity_risk_score"])
	assert.Equal(t, int64(4096), ec.Input["bytes_out"])
	entMap, ok := ec.Input["entity"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, 45.0, entMap["risk_score"])
	assert.Equal(t, []any{"dept:finance", "tier:privileged"}, entMap["peer_groups"])

	// 2. Run multi-event risk escalation against BOTH MemoryEntityResolver and StateStoreEntityResolver (RedisStore).
	backends := []struct {
		name      string
		makeStore func() (state.StateStore, EntityResolver, func(EntityProfile) error, func(float64) error)
	}{
		{
			name: "memory_resolver_and_memory_store",
			makeStore: func() (state.StateStore, EntityResolver, func(EntityProfile) error, func(float64) error) {
				st := state.NewMemoryStore(state.WithClock(clk))
				res := NewMemoryEntityResolver()
				res.SetClock(clk)
				return st, res,
					func(p EntityProfile) error { return res.Upsert("ws-risk", p) },
					func(score float64) error { return res.UpdateRiskScore("ws-risk", "user", "alice", score) }
			},
		},
		{
			name: "statestore_resolver_backed_by_redis_store",
			makeStore: func() (state.StateStore, EntityResolver, func(EntityProfile) error, func(float64) error) {
				mockRedis := state.NewMockRedisClient(state.WithMockClock(clk))
				st := state.NewRedisStore(mockRedis, state.WithRedisClock(clk))
				res := NewStateStoreEntityResolver(st,
					WithEntityResolverClock(clk),
					WithEntityResolverTTL(state.TTLSliding, 24*time.Hour),
				)
				return st, res,
					func(p EntityProfile) error { return res.Upsert(ctx, "ws-risk", p) },
					func(score float64) error { return res.UpdateRiskScore(ctx, "ws-risk", "user", "alice", score) }
			},
		},
	}

	for _, bk := range backends {
		t.Run(bk.name, func(t *testing.T) {
			st, resolver, upsertFn, updateRiskFn := bk.makeStore()

			require.NoError(t, upsertFn(EntityProfile{
				EntityID:   "alice",
				EntityType: "user",
				PeerGroups: []string{"dept:finance", "tier:privileged"},
				RiskScore:  40.0,
				Attributes: map[string]any{"clearance": "high", "mfa_enabled": false},
			}))

			// Update risk score from 40 -> 45 and verify PeerGroups & Attributes are preserved.
			require.NoError(t, updateRiskFn(45.0))
			loaded, err := resolver.Resolve(ctx, "ws-risk", "user", "alice")
			require.NoError(t, err)
			require.NotNil(t, loaded)
			assert.Equal(t, 45.0, loaded.RiskScore)
			assert.Equal(t, []string{"dept:finance", "tier:privileged"}, loaded.PeerGroups)
			assert.Equal(t, "high", loaded.Attributes["clearance"])

			ruleContract := &contract.Contract{
				ID:         "rule_risk_escalation",
				Version:    1,
				StateEpoch: 1,
				Execution: contract.ExecutionSpec{
					Profile:         execctx.ProfileDetect,
					AllowedLateness: "1m",
				},
				State: contract.StateSpec{
					TTL:     "24h",
					TTLMode: "sliding",
				},
				Windows: map[string]contract.WindowSpec{
					"risk_5m": {
						Type:       "sum",
						Duration:   "5m",
						Resolution: "1m",
						DedupBy:    "event_id",
					},
				},
				Outputs: contract.OutputSpec{
					Signals: map[string]contract.SignalSpec{
						"entity_risk_escalation": {
							Cooldown: "5m",
							Stage:    2,
							MaxHops:  1,
						},
					},
				},
			}

			escalationScript := `
ec = exec_context()
inp = ec["input"]
ent = inp["entity"]
base_risk = ent["risk_score"]
delta = inp["risk_delta"]
clearance = ent["attributes"]["clearance"]

win_total = win_sum("risk_5m", ec["entity_id"], delta, ec["event_id"])
total_risk = base_risk + win_total

state_put("last_total_risk", total_risk)
state_put("last_peer_count", len(ec["peer_groups"]))
state_put("last_clearance", clearance)

if total_risk >= 100.0 {
	signal_emit("entity_risk_escalation", "critical", {
		"entity_id": ec["entity_id"],
		"base_risk": base_risk,
		"window_risk": win_total,
		"total_risk": total_risk,
		"clearance": clearance,
	})
}
`

			disp, err := NewDispatcher(DispatcherConfig{
				Store:              st,
				EntityResolver:     resolver,
				Clock:              clk,
				AllowedLatenessMS:  60_000,
				StrictEntityEnrich: true,
			})
			require.NoError(t, err)

			sub := Subscription{
				ID:            "sub-risk",
				WorkspaceUUID: "ws-risk",
				RuleID:        ruleContract.ID,
				Contract:      ruleContract,
				Script:        escalationScript,
				PartitionBy:   "entity",
				Filter: PreFilter{
					Sources:     []string{SourceSecurity},
					EntityTypes: []string{"user"},
					Conditions: []Predicate{
						{Target: TargetField, Key: "risk_delta", Op: OpGT, Value: 0},
					},
				},
			}
			require.NoError(t, disp.RegisterSubscription(sub))

			t0 := clk.Now().UnixMilli()

			// Event 1: base 45 + delta 30 = 75 (< 100) -> no signal yet, state persisted.
			r1, err := disp.ProcessSync(ctx, Event{
				EventID: "risk-e1", WorkspaceUUID: "ws-risk", Source: SourceSecurity,
				EventTimeMS: t0 + 1000, EntityType: "user", EntityID: "alice",
				Fields: map[string]any{"risk_delta": 30.0},
			})
			require.NoError(t, err)
			require.Len(t, r1, 1)
			require.NotNil(t, r1[0].Outcome)
			assert.Empty(t, r1[0].Outcome.EmittedSignals)
			require.NotNil(t, r1[0].EntityProfile)
			assert.Equal(t, 45.0, r1[0].EntityProfile.RiskScore)

			// Event 2: base 45 + window(30+40=70) = 115 (>= 100) -> critical signal emitted!
			r2, err := disp.ProcessSync(ctx, Event{
				EventID: "risk-e2", WorkspaceUUID: "ws-risk", Source: SourceSecurity,
				EventTimeMS: t0 + 2000, EntityType: "user", EntityID: "alice",
				Fields: map[string]any{"risk_delta": 40.0},
			})
			require.NoError(t, err)
			require.Len(t, r2, 1)
			require.NotNil(t, r2[0].Outcome)
			require.Len(t, r2[0].Outcome.EmittedSignals, 1)
			sig := r2[0].Outcome.EmittedSignals[0]
			assert.Equal(t, "entity_risk_escalation", sig.SignalName)
			assert.Equal(t, "critical", sig.Severity)
			assert.Equal(t, "alice", sig.EntityID)
			assert.Equal(t, 115.0, sig.Payload["total_risk"])
			assert.Equal(t, "high", sig.Payload["clearance"])

			// Event 3: base 45 + window(30+40+20=90) = 135 within 5m cooldown -> signal suppressed atomically!
			r3, err := disp.ProcessSync(ctx, Event{
				EventID: "risk-e3", WorkspaceUUID: "ws-risk", Source: SourceSecurity,
				EventTimeMS: t0 + 3000, EntityType: "user", EntityID: "alice",
				Fields: map[string]any{"risk_delta": 20.0},
			})
			require.NoError(t, err)
			require.Len(t, r3, 1)
			assert.Empty(t, r3[0].Outcome.EmittedSignals)
			assert.Len(t, r3[0].Outcome.SuppressedSignals, 1)

			// Verify persisted rule state & metrics.
			part := PartitionKeyFor(Event{WorkspaceUUID: "ws-risk", EntityID: "alice"}, sub)
			rec, err := st.Get(ctx, part, "rule:"+ruleContract.ID, "last_total_risk", clk.Now().UnixMilli())
			require.NoError(t, err)
			val, err := session.DecodeStateValue(rec)
			require.NoError(t, err)
			assert.Equal(t, 135.0, val)

			recPeers, err := st.Get(ctx, part, "rule:"+ruleContract.ID, "last_peer_count", clk.Now().UnixMilli())
			require.NoError(t, err)
			peerCnt, err := session.DecodeStateValue(recPeers)
			require.NoError(t, err)
			assert.Equal(t, int64(2), peerCnt)

			stats := disp.Stats()
			assert.Equal(t, uint64(3), stats.Executed)
			assert.Equal(t, uint64(3), stats.EntityEnriched)
			assert.Equal(t, uint64(1), stats.SignalsEmitted)
			assert.Equal(t, uint64(0), stats.EntityEnrichErrors)
		})
	}
}

func TestStateStoreEntityResolverDeleteAndTTL(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC))
	store := state.NewMemoryStore(state.WithClock(clk))

	res := NewStateStoreEntityResolver(store,
		WithEntityResolverClock(clk),
		WithEntityResolverTTL(state.TTLFixed, 30*time.Second),
	)

	require.NoError(t, res.Upsert(ctx, "ws-ttl", EntityProfile{
		EntityID:   "host-1",
		EntityType: "host",
		PeerGroups: []string{"prod-web"},
		RiskScore:  12.5,
	}))

	// Separate resolver instance over the same StateStore resolves the persisted profile.
	res2 := NewStateStoreEntityResolver(store, WithEntityResolverClock(clk))
	p, err := res2.Resolve(ctx, "ws-ttl", "host", "host-1")
	require.NoError(t, err)
	require.NotNil(t, p)
	assert.Equal(t, 12.5, p.RiskScore)

	// Delete removes the profile cleanly.
	require.NoError(t, res.Delete(ctx, "ws-ttl", "host", "host-1"))
	p, err = res2.Resolve(ctx, "ws-ttl", "host", "host-1")
	require.NoError(t, err)
	assert.Nil(t, p)

	// Re-insert and verify TTL expiration.
	require.NoError(t, res.Upsert(ctx, "ws-ttl", EntityProfile{
		EntityID:   "host-2",
		EntityType: "host",
		RiskScore:  80.0,
	}))
	clk.Advance(31 * time.Second)
	p, err = res.Resolve(ctx, "ws-ttl", "host", "host-2")
	require.NoError(t, err)
	assert.Nil(t, p)
}

func TestDispatcherAtomicDiscardOnErrorAndCancel(t *testing.T) {
	clk := execctx.NewVirtualClock(time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC))
	store := state.NewMemoryStore(state.WithClock(clk))

	disp, err := NewDispatcher(DispatcherConfig{
		Store: store,
		Clock: clk,
	})
	require.NoError(t, err)

	// 1. Script writes partial state then exhausts fuel -> session aborted & discarded, zero state committed.
	subFuel := Subscription{
		ID:            "sub-fuel-fail",
		WorkspaceUUID: "ws-fail",
		RuleID:        "rule_fuel_fail",
		Fuel:          500,
		Script: `
state_put("partial_key", "must_not_persist")
for ;; {}
`,
		Filter: PreFilter{Sources: []string{SourceLog}},
	}
	require.NoError(t, disp.RegisterSubscription(subFuel))

	results, err := disp.ProcessSync(context.Background(), Event{
		EventID: "fail-1", WorkspaceUUID: "ws-fail", Source: SourceLog, EventTimeMS: clk.Now().UnixMilli(),
	})
	require.Error(t, err)
	require.Len(t, results, 1)
	assert.Error(t, results[0].Err)
	assert.Nil(t, results[0].Outcome)

	part := PartitionKeyFor(Event{WorkspaceUUID: "ws-fail"}, subFuel)
	_, gerr := store.Get(context.Background(), part, "rule:rule_fuel_fail", "partial_key", clk.Now().UnixMilli())
	assert.ErrorIs(t, gerr, state.ErrKeyNotFound)
	assert.Equal(t, uint64(1), disp.Stats().Failed)
	assert.Equal(t, uint64(0), disp.Stats().Executed)

	// 2. Context cancellation during script execution -> aborts VM with ErrCancelled and commits nothing.
	subCancel := Subscription{
		ID:            "sub-cancel",
		WorkspaceUUID: "ws-cancel",
		RuleID:        "rule_cancel",
		Fuel:          10_000_000,
		Script: `
state_put("cancel_key", "must_not_persist")
for ;; {}
`,
		Filter: PreFilter{Sources: []string{SourceSecurity}},
	}
	require.NoError(t, disp.RegisterSubscription(subCancel))

	cancelCtx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(15 * time.Millisecond)
		cancel()
	}()
	results2, err := disp.ProcessSync(cancelCtx, Event{
		EventID: "cancel-1", WorkspaceUUID: "ws-cancel", Source: SourceSecurity, EventTimeMS: clk.Now().UnixMilli(),
	})
	require.Error(t, err)
	require.Len(t, results2, 1)
	assert.True(t, errors.Is(results2[0].Err, arbiter.ErrCancelled) || errors.Is(results2[0].Err, context.Canceled),
		"expected ErrCancelled or context.Canceled, got %v", results2[0].Err)

	part2 := PartitionKeyFor(Event{WorkspaceUUID: "ws-cancel"}, subCancel)
	_, gerr = store.Get(context.Background(), part2, "rule:rule_cancel", "cancel_key", clk.Now().UnixMilli())
	assert.ErrorIs(t, gerr, state.ErrKeyNotFound)
}

func TestConcurrentDispatchSafetyUnderRace(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.Date(2026, 12, 29, 14, 0, 0, 0, time.UTC))
	store := state.NewMemoryStore(state.WithClock(clk))
	resolver := NewStateStoreEntityResolver(store, WithEntityResolverClock(clk))

	for i := 0; i < 8; i++ {
		require.NoError(t, resolver.Upsert(ctx, "ws-race", EntityProfile{
			EntityID:   fmt.Sprintf("user-%d", i),
			EntityType: "user",
			PeerGroups: []string{"group:alpha"},
			RiskScore:  float64(i * 10),
			Attributes: map[string]any{"idx": i},
		}))
	}

	var totalResults atomic.Int64
	disp, err := NewDispatcher(DispatcherConfig{
		Store:              store,
		EntityResolver:     resolver,
		Clock:              clk,
		WorkerCount:        8,
		QueueCapacity:      256,
		BackpressurePolicy: BackpressureBlock,
		EnqueueTimeout:     2 * time.Second,
		AllowedLatenessMS:  60_000,
		OnResult: func(r DispatchResult) {
			if r.Err == nil {
				totalResults.Add(1)
			}
		},
	})
	require.NoError(t, err)

	baseScript := `
ec = exec_context()
cur = state_get("hits")
n = 0
if cur["exists"] {
	n = cur["value"]
}
state_put("hits", n + 1)
`
	for s := 0; s < 3; s++ {
		require.NoError(t, disp.RegisterSubscription(Subscription{
			ID:            fmt.Sprintf("sub-race-%d", s),
			WorkspaceUUID: "ws-race",
			RuleID:        fmt.Sprintf("rule_race_%d", s),
			PartitionBy:   "entity",
			Script:        baseScript,
			Filter: PreFilter{
				Sources: []string{SourceSecurity, SourceLog},
				Conditions: []Predicate{
					{Target: TargetField, Key: "score", Op: OpGTE, Value: 50},
				},
			},
		}))
	}

	disp.Start(ctx)

	baseTS := clk.Now().UnixMilli()
	const producers = 8
	const eventsPerProducer = 40

	var wg sync.WaitGroup
	// Concurrent event producers (mix of matching, non-matching, and shared-entity events).
	for p := 0; p < producers; p++ {
		wg.Add(1)
		go func(pid int) {
			defer wg.Done()
			for j := 0; j < eventsPerProducer; j++ {
				score := 20
				if j%2 == 0 {
					score = 80
				}
				ev := Event{
					EventID:       fmt.Sprintf("p%d-e%d", pid, j),
					WorkspaceUUID: "ws-race",
					Source:        SourceSecurity,
					EventTimeMS:   baseTS + int64(j*10),
					EntityType:    "user",
					EntityID:      fmt.Sprintf("user-%d", (pid+j)%8),
					Cursor:        fmt.Sprintf("c-%d-%d", pid, j),
					Tags:          map[string]string{"env": "prod"},
					Fields:        map[string]any{"score": score},
				}
				_, _ = disp.Submit(ctx, ev)
			}
		}(p)
	}

	// Concurrent IDKV entity risk updates + stats/checkpoint readers + dynamic rule churn.
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 30; i++ {
			_ = resolver.UpdateRiskScore(ctx, "ws-race", "user", fmt.Sprintf("user-%d", i%8), float64(50+i))
			_ = disp.Stats()
			_ = disp.Watermark().AllCheckpoints()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 15; i++ {
			id := fmt.Sprintf("sub-temp-%d", i%3)
			_ = disp.RegisterSubscription(Subscription{
				ID:            id,
				WorkspaceUUID: "ws-ephemeral",
				Script:        `v = 1`,
				Filter:        PreFilter{Sources: []string{SourceAgent}},
			})
			_ = disp.UnregisterSubscription(id)
		}
	}()

	wg.Wait()
	disp.Close()

	// Concurrent Submit after Close returns ErrQueueClosed with zero panic.
	_, err = disp.Submit(ctx, Event{EventID: "after-close", WorkspaceUUID: "ws-race", Source: SourceSecurity})
	assert.ErrorIs(t, err, ErrQueueClosed)

	st := disp.Stats()
	expectedMatched := uint64(producers * (eventsPerProducer / 2) * 3)
	assert.Equal(t, uint64(producers*eventsPerProducer), st.Received)
	assert.Equal(t, uint64(producers*(eventsPerProducer/2)), st.FilteredOut)
	assert.Equal(t, expectedMatched, st.Matched)
	assert.Equal(t, expectedMatched, st.Executed)
	assert.Equal(t, uint64(0), st.Failed)
	assert.Equal(t, int64(expectedMatched), totalResults.Load())
}

type errResolver struct {
	err error
}

func (e errResolver) Resolve(_ context.Context, _, _, _ string) (*EntityProfile, error) {
	return nil, e.err
}

func TestDispatcherEnrichErrorModesShadowAndReadySentinel(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC))

	t.Run("strict_vs_best_effort_entity_enrich", func(t *testing.T) {
		sub := Subscription{
			ID:            "sub-enr",
			WorkspaceUUID: "ws-enr",
			RuleID:        "rule_enr",
			Script:        `state_put("ok", true)`,
			Filter:        PreFilter{Sources: []string{SourceLog}},
		}
		ev := Event{
			EventID: "e-1", WorkspaceUUID: "ws-enr", Source: SourceLog,
			EntityType: "user", EntityID: "bob", EventTimeMS: clk.Now().UnixMilli(),
		}

		// StrictEntityEnrich=true fails closed before VM execution.
		dStrict, err := NewDispatcher(DispatcherConfig{
			Clock:              clk,
			EntityResolver:     errResolver{err: errors.New("idkv timeout")},
			StrictEntityEnrich: true,
		})
		require.NoError(t, err)
		require.NoError(t, dStrict.RegisterSubscription(sub))
		res, err := dStrict.ProcessSync(ctx, ev)
		require.Error(t, err)
		require.Len(t, res, 1)
		assert.Error(t, res[0].EnrichErr)
		assert.Equal(t, uint64(1), dStrict.Stats().EntityEnrichErrors)
		assert.Equal(t, uint64(1), dStrict.Stats().Failed)
		assert.Equal(t, uint64(0), dStrict.Stats().Executed)

		// StrictEntityEnrich=false records enrich error but still executes rule.
		dBest, err := NewDispatcher(DispatcherConfig{
			Clock:              clk,
			EntityResolver:     errResolver{err: errors.New("idkv timeout")},
			StrictEntityEnrich: false,
		})
		require.NoError(t, err)
		require.NoError(t, dBest.RegisterSubscription(sub))
		res2, err := dBest.ProcessSync(ctx, ev)
		require.NoError(t, err)
		require.Len(t, res2, 1)
		assert.Error(t, res2[0].EnrichErr)
		assert.Nil(t, res2[0].EntityProfile)
		assert.Equal(t, uint64(1), dBest.Stats().EntityEnrichErrors)
		assert.Equal(t, uint64(1), dBest.Stats().Executed)
	})

	t.Run("shadow_profile_zero_production_writes", func(t *testing.T) {
		store := state.NewMemoryStore(state.WithClock(clk))
		disp, err := NewDispatcher(DispatcherConfig{Store: store, Clock: clk})
		require.NoError(t, err)
		sub := Subscription{
			ID:            "sub-shadow",
			WorkspaceUUID: "ws-sh",
			RuleID:        "rule_shadow",
			Profile:       execctx.ProfileShadow,
			Script:        `state_put("shadow_k", "isolated")`,
			Filter:        PreFilter{Sources: []string{SourceSecurity}},
		}
		require.NoError(t, disp.ReplaceSubscriptions([]Subscription{sub}))

		res, err := disp.ProcessSync(ctx, Event{
			EventID: "sh-1", WorkspaceUUID: "ws-sh", Source: SourceSecurity, EventTimeMS: clk.Now().UnixMilli(),
		})
		require.NoError(t, err)
		require.Len(t, res, 1)
		require.NotNil(t, res[0].Outcome)
		assert.Len(t, res[0].Outcome.IsolatedMutations, 1)

		part := PartitionKeyFor(Event{WorkspaceUUID: "ws-sh"}, sub)
		_, gerr := store.Get(ctx, part, "rule:rule_shadow", "shadow_k", clk.Now().UnixMilli())
		assert.ErrorIs(t, gerr, state.ErrKeyNotFound)
	})

	t.Run("redis_require_ready_sentinel", func(t *testing.T) {
		mockRedis := state.NewMockRedisClient(state.WithMockClock(clk))
		redisStore := state.NewRedisStore(mockRedis, state.WithRedisClock(clk))
		disp, err := NewDispatcher(DispatcherConfig{
			Store:                redisStore,
			Clock:                clk,
			RequireReadySentinel: true,
		})
		require.NoError(t, err)
		sub := Subscription{
			ID:            "sub-ready",
			WorkspaceUUID: "ws-ready",
			RuleID:        "rule_ready",
			Script:        `state_put("k", 1)`,
			Filter:        PreFilter{Sources: []string{SourceLog}},
		}
		require.NoError(t, disp.RegisterSubscription(sub))

		// Uninitialized partition must fail closed when RequireReadySentinel is true.
		_, err = disp.ProcessSync(ctx, Event{
			EventID: "r-uninit", WorkspaceUUID: "ws-ready", Source: SourceLog, EventTimeMS: clk.Now().UnixMilli(),
		})
		require.ErrorIs(t, err, state.ErrPartitionBlocked)

		// Hydrating partition to PartitionReady allows atomic commit.
		part := PartitionKeyFor(Event{WorkspaceUUID: "ws-ready"}, sub)
		require.NoError(t, redisStore.SetLifecycleState(ctx, part, state.PartitionReady, 1))

		res, err := disp.ProcessSync(ctx, Event{
			EventID: "r-ready", WorkspaceUUID: "ws-ready", Source: SourceLog, EventTimeMS: clk.Now().UnixMilli() + 1000,
		})
		require.NoError(t, err)
		require.Len(t, res, 1)
		assert.NoError(t, res[0].Err)
		assert.Equal(t, uint64(1), disp.Stats().Executed)
	})
}

func BenchmarkRouterNonMatching(b *testing.B) {
	r := NewRouter()
	for i := 0; i < 64; i++ {
		_ = r.Register(Subscription{
			ID:            fmt.Sprintf("sub-%d", i),
			WorkspaceUUID: fmt.Sprintf("ws-%d", i),
			Filter: PreFilter{
				Sources:   []string{SourceSecurity},
				TagEquals: map[string]string{"env": "prod"},
			},
		})
	}
	ev := Event{
		EventID:       "bench-miss",
		WorkspaceUUID: "ws-unrelated",
		Source:        SourceLog,
		Tags:          map[string]string{"env": "dev"},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if m := r.Match(ev); len(m) != 0 {
			b.Fatal("unexpected match")
		}
	}
}
