package trigger

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestTriggerConvertsDimensionTagsToStrings(t *testing.T) {
	tr := NewTr()
	tr.Trigger(
		"result",
		"critical",
		map[string]any{
			"str":    "value",
			"int":    int64(12),
			"float":  1.25,
			"bool":   true,
			"nil":    nil,
			"list":   []any{int64(1), "a"},
			"object": map[string]any{"host": "h1"},
		},
		map[string]any{},
		"",
	)

	got := tr.Result()
	if len(got) != 1 {
		t.Fatalf("expected 1 trigger result, got %d", len(got))
	}

	wantTags := map[string]string{
		"str":    "value",
		"int":    "12",
		"float":  "1.25",
		"bool":   "true",
		"nil":    "null",
		"list":   `[1,"a"]`,
		"object": `{"host":"h1"}`,
	}
	if !reflect.DeepEqual(got[0].DimensionTags, wantTags) {
		t.Fatalf("expected dimension tags %#v, got %#v", wantTags, got[0].DimensionTags)
	}
}

func TestDimensionTagValueToStringFallsBackWhenJSONUnsupported(t *testing.T) {
	got := dimensionTagValueToString(func() {})
	if got == "" {
		t.Fatal("expected fallback string for unsupported JSON value")
	}
}

func TestConcurrentTriggerSnapshots(t *testing.T) {
	tr := NewTr()
	data := map[string]any{"id": 1}
	tr.Trigger(0, "first", nil, data, "")
	data["id"] = 2
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 100 {
			tr.Trigger(1, "next", nil, nil, "")
		}
	})
	for range 100 {
		got := tr.Result()
		if got[0].Status != "first" || got[0].RelatedData["id"] != 1 {
			t.Fatal("trigger snapshot was mutated")
		}
		got[0].Status = "changed"
		got[0].RelatedData["id"] = 3
	}
	wg.Wait()
}

func TestDimensionTagValueToStringFloatParityWithJSON(t *testing.T) {
	floats := []float64{
		0,
		math.Copysign(0, -1),
		1.25,
		-42.5,
		1e-5,
		1e-6,
		1e-7,
		1e6,
		1e20,
		1e21,
	}
	for _, f := range floats {
		wantB, err := json.Marshal(f)
		if err != nil {
			t.Fatalf("json.Marshal(%v) failed: %v", f, err)
		}
		got := dimensionTagValueToString(f)
		if got != string(wantB) {
			t.Fatalf("mismatch for %v: got %q, want %q", f, got, string(wantB))
		}
	}

	if got := dimensionTagValueToString(math.NaN()); got != "NaN" {
		t.Fatalf("expected NaN, got %q", got)
	}
	if got := dimensionTagValueToString(math.Inf(1)); got != "+Inf" {
		t.Fatalf("expected +Inf, got %q", got)
	}
}

func TestTriggerEmptyResultRemainsNil(t *testing.T) {
	tr := NewTr()
	if tr.Result() != nil {
		t.Fatalf("expected nil result for fresh trigger, got %#v", tr.Result())
	}
	if tr.DroppedCount() != 0 {
		t.Fatalf("expected 0 dropped triggers, got %d", tr.DroppedCount())
	}
}

func TestTriggerItemLimitAndDroppedCount(t *testing.T) {
	tr := NewTrWithLimits(3, DefaultMaxTriggerBytes)
	for i := 0; i < 3; i++ {
		if err := tr.TriggerChecked(i, "high", nil, nil, ""); err != nil {
			t.Fatalf("unexpected error on item %d: %v", i, err)
		}
	}

	if err := tr.TriggerChecked(3, "high", nil, nil, ""); !errors.Is(err, ErrTriggerLimitExceeded) {
		t.Fatalf("expected ErrTriggerLimitExceeded, got %v", err)
	}
	// Legacy Trigger() silently drops and increments DroppedCount().
	tr.Trigger(4, "high", nil, nil, "")

	if got := len(tr.Result()); got != 3 {
		t.Fatalf("expected 3 retained triggers, got %d", got)
	}
	if got := tr.DroppedCount(); got != 2 {
		t.Fatalf("expected DroppedCount 2, got %d", got)
	}
}

func TestTriggerByteLimit(t *testing.T) {
	tr := NewTrWithLimits(100, 256)

	if err := tr.TriggerChecked("ok", "info", map[string]any{"k": "v"}, nil, ""); err != nil {
		t.Fatalf("expected small item to fit, got %v", err)
	}

	largePayload := strings.Repeat("x", 300)
	if err := tr.TriggerChecked(largePayload, "critical", nil, nil, ""); !errors.Is(err, ErrTriggerBytesExceeded) {
		t.Fatalf("expected ErrTriggerBytesExceeded, got %v", err)
	}
	if tr.DroppedCount() != 1 {
		t.Fatalf("expected DroppedCount 1, got %d", tr.DroppedCount())
	}
	if len(tr.Result()) != 1 {
		t.Fatalf("expected 1 retained trigger, got %d", len(tr.Result()))
	}
}

func TestTriggerLegacyUnboundedPreserved(t *testing.T) {
	tr := NewTr()
	total := DefaultMaxTriggers + 25
	for i := 0; i < total; i++ {
		tr.Trigger(i, "low", map[string]any{"k": i}, nil, "")
	}
	if len(tr.Result()) != total {
		t.Fatalf("expected legacy NewTr() to retain all %d triggers without silent truncation, got %d", total, len(tr.Result()))
	}
	if tr.DroppedCount() != 0 {
		t.Fatalf("expected 0 dropped triggers for unbounded legacy NewTr(), got %d", tr.DroppedCount())
	}

	// Bounded NewTrWithLimits(0, 0) applies default caps.
	bounded := NewTrWithLimits(0, 0)
	for i := 0; i < total; i++ {
		bounded.Trigger(i, "low", nil, nil, "")
	}
	if len(bounded.Result()) != DefaultMaxTriggers {
		t.Fatalf("expected %d retained triggers on bounded Trigger, got %d", DefaultMaxTriggers, len(bounded.Result()))
	}
	if bounded.DroppedCount() != 25 {
		t.Fatalf("expected 25 dropped triggers on bounded Trigger, got %d", bounded.DroppedCount())
	}
}

func TestTriggerZeroAndNonPositiveLimitsUseDefaults(t *testing.T) {
	tr := NewTrWithLimits(0, -10)
	maxItems, maxBytes := tr.effectiveLimits()
	if maxItems != DefaultMaxTriggers || maxBytes != DefaultMaxTriggerBytes {
		t.Fatalf("unexpected effective limits: items=%d bytes=%d", maxItems, maxBytes)
	}

	var zeroTr Trigger
	maxItems, maxBytes = zeroTr.effectiveLimits()
	if maxItems != DefaultMaxTriggers || maxBytes != DefaultMaxTriggerBytes {
		t.Fatalf("unexpected zero-value effective limits: items=%d bytes=%d", maxItems, maxBytes)
	}
}

func TestTriggerConcurrentAccess(t *testing.T) {
	tr := NewTrWithLimits(50, DefaultMaxTriggerBytes)
	var wg sync.WaitGroup
	for g := 0; g < 10; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				tr.Trigger(id*100+i, "info", map[string]any{"g": id}, nil, "")
				_ = tr.Result()
				_ = tr.DroppedCount()
			}
		}(g)
	}
	wg.Wait()

	if got := len(tr.Result()); got != 50 {
		t.Fatalf("expected 50 retained triggers, got %d", got)
	}
	if got := tr.DroppedCount(); got != 50 {
		t.Fatalf("expected 50 dropped triggers, got %d", got)
	}
}
