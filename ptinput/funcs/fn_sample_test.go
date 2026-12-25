// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/ptinput"
)

func TestSample(t *testing.T) {
	cases := []struct {
		name, pl, in string
		fail         bool
		outKey       string
	}{
		{
			name: "fifty-fifty",
			in:   `dummy input`,
			pl: `
if sample(0.5) {
	add_key(hello, "world")
}
			`,
			fail:   false,
			outKey: "hello",
		},
		{
			name: "definite",
			in:   `dummy input`,
			pl: `
if sample(1) {
	add_key(hello, "world")
}
			`,
			fail:   false,
			outKey: "hello",
		},
		{
			name: "expression as arg",
			in:   `dummy input`,
			pl: `
if sample(2 * 0.1) {
	add_key(hello, "world")
}
			`,
			fail:   false,
			outKey: "hello",
		},
		{
			name: "negative probability",
			in:   `dummy input`,
			pl: `
sample(-0.5)
			`,
			fail: true,
		},
		{
			name: "probability out of range",
			in:   `dummy input`,
			pl: `
sample(2)
			`,
			fail: true,
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner, err := NewTestingRunner(tc.pl)
			if err != nil {
				if tc.fail {
					t.Logf("[%d]expect error: %s", idx, err)
				} else {
					t.Errorf("[%d] failed: %s", idx, err)
				}
				return
			}

			pt := ptinput.NewPlPt(
				point.Logging, "test", nil, map[string]any{"message": tc.in}, time.Now())
			errR := runScript(runner, pt)

			if errR != nil {
				t.Fatal(errR.Error())
			}

			if v, _, err := pt.Get(tc.outKey); err == nil {
				t.Logf("k/v pair `%s = %s` has been added to output", tc.outKey, v)
			}
			t.Logf("[%d] PASS", idx)
		})
	}
}

func TestSampleBoundariesAndInvalidReturn(t *testing.T) {
	// sample(0) must never return true (fixes <= off-by-one).
	runnerZero, err := NewTestingRunner(`add_key(res, sample(0))`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": ""}, time.Now())
		if errR := runScript(runnerZero, pt); errR != nil {
			t.Fatal(errR)
		}
		v, _, err := pt.Get("res")
		if err != nil || v != false {
			t.Fatalf("sample(0) expected false, got v=%v err=%v", v, err)
		}
	}

	// sample(1) must always return true.
	runnerOne, err := NewTestingRunner(`add_key(res, sample(1))`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": ""}, time.Now())
		if errR := runScript(runnerOne, pt); errR != nil {
			t.Fatal(errR)
		}
		v, _, err := pt.Get("res")
		if err != nil || v != true {
			t.Fatalf("sample(1) expected true, got v=%v err=%v", v, err)
		}
	}

	// Out-of-range probability must still return false on the return register.
	runnerInvalid, err := NewTestingRunner(`r = sample(2); add_key(res, r)`)
	if err != nil {
		t.Fatal(err)
	}
	pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": ""}, time.Now())
	if errR := runScript(runnerInvalid, pt); errR != nil {
		t.Fatal(errR)
	}
	v, _, err := pt.Get("res")
	if err != nil || v != false {
		t.Fatalf("sample(2) expected false, got v=%v err=%v", v, err)
	}

	// Integer arithmetic expression works cleanly.
	runnerIntArith, err := NewTestingRunner(`add_key(r0, sample(1 - 1)); add_key(r1, sample(2 - 1))`)
	if err != nil {
		t.Fatal(err)
	}
	pt2 := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": ""}, time.Now())
	if errR := runScript(runnerIntArith, pt2); errR != nil {
		t.Fatal(errR)
	}
	v0, _, err := pt2.Get("r0")
	if err != nil || v0 != false {
		t.Fatalf("sample(1 - 1) expected false, got v=%v err=%v", v0, err)
	}
	v1, _, err := pt2.Get("r1")
	if err != nil || v1 != true {
		t.Fatalf("sample(2 - 1) expected true, got v=%v err=%v", v1, err)
	}
}
