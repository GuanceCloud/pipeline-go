// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package trigger

import (
	"errors"
	"strings"
	"testing"
)

func TestHardening_P2_03_TriggerDeepCopyAndCycleRejection(t *testing.T) {
	t.Run("mutating_input_or_result_does_not_mutate_stored_trigger", func(t *testing.T) {
		tr := NewTrWithLimits(10, 1024)
		rel := map[string]any{
			"nested": map[string]any{"k": "orig"},
			"items":  []any{"a"},
		}
		if err := tr.TriggerChecked("ok", "high", map[string]any{"t": "1"}, rel, "ws"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		// Mutate input map after enqueue (attempting post-enqueue byte budget bypass).
		rel["nested"].(map[string]any)["k"] = strings.Repeat("Z", 5000)
		rel["items"] = []any{"mutated"}

		got := tr.Result()
		if len(got) != 1 {
			t.Fatalf("expected 1 trigger, got %d", len(got))
		}
		if got[0].RelatedData["nested"].(map[string]any)["k"] != "orig" {
			t.Fatalf("input mutation leaked into stored trigger: %#v", got[0].RelatedData)
		}

		// Mutate returned Result() copy and verify internal store stays intact.
		got[0].RelatedData["nested"].(map[string]any)["k"] = "tampered_from_result"
		got[0].DimensionTags["t"] = "tampered"

		gotAgain := tr.Result()
		if gotAgain[0].RelatedData["nested"].(map[string]any)["k"] != "orig" {
			t.Fatalf("Result() mutation leaked into stored trigger: %#v", gotAgain[0].RelatedData)
		}
		if gotAgain[0].DimensionTags["t"] != "1" {
			t.Fatalf("DimensionTags mutation leaked into stored trigger: %#v", gotAgain[0].DimensionTags)
		}
	})

	t.Run("cyclic_and_non_json_payloads_rejected_cleanly", func(t *testing.T) {
		tr := NewTr()

		cyclic := map[string]any{}
		cyclic["self"] = cyclic
		if err := tr.TriggerChecked("ok", "high", nil, cyclic, ""); !errors.Is(err, ErrTriggerInvalidPayload) {
			t.Fatalf("expected ErrTriggerInvalidPayload for cyclic map, got %v", err)
		}

		if err := tr.TriggerChecked(func() {}, "high", nil, nil, ""); !errors.Is(err, ErrTriggerInvalidPayload) {
			t.Fatalf("expected ErrTriggerInvalidPayload for func result, got %v", err)
		}

		if len(tr.Result()) != 0 {
			t.Fatalf("invalid payloads must not be enqueued, got %d", len(tr.Result()))
		}
		if tr.DroppedCount() != 2 {
			t.Fatalf("expected DroppedCount=2, got %d", tr.DroppedCount())
		}
	})
}
