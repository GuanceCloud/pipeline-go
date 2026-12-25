package trigger

import (
	"encoding/json"
	"math"
	"reflect"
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
