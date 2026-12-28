// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	tu "github.com/GuanceCloud/cliutils/testutil"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGrok(t *testing.T) {
	cases := []struct {
		name, pl, in string
		expected     interface{}
		fail         bool
		outkey       string
	}{
		{
			name: "normal_return_t",
			pl: `
add_pattern("_second", "(?:(?:[0-5]?[0-9]|60)(?:[:.,][0-9]+)?)")
add_pattern("_minute", "(?:[0-5][0-9])")
add_pattern("_hour", "(?:2[0123]|[01]?[0-9])")
add_pattern("time", "([^0-9]?)%{_hour:hour}:%{_minute:minute}(?::%{_second:second})([^0-9]?)")
add_key(grok_match_ok, grok(_, "%{time}"))`,
			in:       "12:13:14.123",
			expected: true,
			outkey:   "grok_match_ok",
		},
		{
			name: "normal_return_f",
			pl: `
add_pattern("_second", "(?:(?:[0-5]?[0-9]|60)(?:[:.,][0-9]+)?)")
add_pattern("_minute", "(?:[0-5][0-9])")
add_pattern("_hour", "(?:2[0123]|[01]?[0-9])")
add_pattern("time", "([^0-9]?)%{_hour:hour}:%{_minute:minute}(?::%{_second:second})([^0-9]?)")
add_key(grok_match_ok, grok(_, "%{time}"))`,
			in:       "12 :13:14.123",
			expected: false,
			outkey:   "grok_match_ok",
		},
		{
			name: "normal_return_sample_t",
			pl: `
add_key(grok_match_ok, grok(_, "12 :13:14.123"))`,
			in:       "12 :13:14.123",
			expected: true,
			outkey:   "grok_match_ok",
		},
		{
			name: "normal_return_sample_f",
			pl: `
add_key(grok_match_ok, grok(_, "12 :13:14.123"))`,
			in:       "12:13:14.123",
			expected: false,
			outkey:   "grok_match_ok",
		},
		{
			name: "normal",
			pl: `
add_pattern("_second", "(?:(?:[0-5]?[0-9]|60)(?:[:.,][0-9]+)?)")
add_pattern("_minute", "(?:[0-5][0-9])")
add_pattern("_hour", "(?:2[0123]|[01]?[0-9])")
add_pattern("time", "([^0-9]?)%{_hour:hour}:%{_minute:minute}(?::%{_second:second})([^0-9]?)")
grok(_, "%{time}")`,
			in:       "12:13:14.123",
			expected: "14.123",
			outkey:   "second",
		},
		{
			name: "normal",
			pl: `
add_pattern("_second", "(?:(?:[0-5]?[0-9]|60)(?:[:.,][0-9]+)?)")
add_pattern("_minute", "(?:[0-5][0-9])")
add_pattern("_hour", "(?:2[0123]|[01]?[0-9])")
add_pattern("time", "([^0-9]?)%{_hour:hour}:%{_minute:minute}(?::%{_second:second})([^0-9]?)")
grok(_, "%{time}")`,
			in:       "12:13:14",
			expected: "13",
			outkey:   "minute",
		},
		{
			name: "normal",
			pl: `
add_pattern("_second", "(?:(?:[0-5]?[0-9]|60)(?:[:.,][0-9]+)?)")
add_pattern("_minute", "(?:[0-5][0-9])")
add_pattern("_hour", "(?:2[0123]|[01]?[0-9])")
add_pattern("time", "([^0-9]?)%{_hour:hour}:%{_minute:minute}(?::%{_second:second})([^0-9]?)")
grok(_, "%{time}")`,
			in:       "12:13:14",
			expected: "12",
			outkey:   "hour",
		},
		{
			name: "normal",
			pl: `
add_pattern("_second", "(?:(?:[0-5]?[0-9]|60)(?:[:.,][0-9]+)?)")
add_pattern("_minute", "(?:[0-5][0-9])")
add_pattern("_hour", "(?:2[0123]|[01]?[0-9])")
add_pattern("time", "([^0-9]?)%{_hour:hour}:%{_minute:minute}(?::%{_second:second})([^0-9]?)")
grok(_, "%{time}")`,
			in:       "12:13:14",
			expected: "14",
			outkey:   "second",
		},
		{
			name: "normal",
			pl: `
add_pattern("time", "%{NUMBER:time:float}")
grok(_, '''%{time}
%{WORD:word:string}
	%{WORD:code:int}
%{WORD:w1}''')`,
			in: `1.1
s
	123cvf
aa222`,
			expected: int64(0),
			outkey:   "code",
		},
		{
			name: "normal",
			pl: `
add_pattern("time", "%{NUMBER:time:float}")
grok(_, '''%{time}
%{WORD:word:string}
	%{WORD:code:int}
%{WORD:w1}''')`,
			in: `1.1
s
	123
aa222`,
			expected: int64(123),
			outkey:   "code",
		},
		{
			name: "normal",
			pl: `
add_pattern("time", "%{NUMBER:time:float}")
grok(_, '''%{time}
%{WORD:word:str}
	%{WORD:code:int}
%{WORD:w1}''')`,
			in: `1.1
s
	123
aa222`,
			expected: int64(123),
			outkey:   "code",
		},
		{
			name: "normal",
			pl: `
add_pattern("_second", "(?:(?:[0-5]?[0-9]|60)(?:[:.,][0-9]+)?)")
add_pattern("_minute", "(?:[0-5][0-9])")
add_pattern("_hour", "(?:2[0123]|[01]?[0-9])")
add_pattern("time", "([^0-9]?)%{_hour:hour:string}:%{_minute:minute:int}(?::%{_second:second:float})([^0-9]?)")
grok(_, "%{WORD:date} %{time}")`,
			in:       "2021/1/11 2:13:14.123",
			expected: float64(14.123),
			outkey:   "second",
		},
		{
			name: "trim_space",
			in:   " not_space ",
			pl: `add_pattern("d", "[\\s\\S]*")
			grok(_, "%{d:item}")`,
			expected: "not_space",
			outkey:   "item",
		},
		{
			name: "trim_space, enable",
			in:   " not_space ",
			pl: `add_pattern("d", "[\\s\\S]*")
			grok(_, "%{d:item}", true)`,
			expected: "not_space",
			outkey:   "item",
		},
		{
			name: "trim_space, disable",
			in:   " not_space ",
			pl: `add_pattern("d", "[\\s\\S]*")
			grok(_, "%{d:item}", false)`,
			expected: " not_space ",
			outkey:   "item",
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

			if tc.fail {
				t.Logf("[%d]expect error: %s", idx, errR.Error())
			}
			v, _, _ := pt.Get(tc.outkey)
			tu.Equals(t, tc.expected, v)
			t.Logf("[%d] PASS", idx)
		})
	}
}

func TestGrokRunObserver(t *testing.T) {
	events := make(chan GrokRunInfo, 1)
	SetGrokRunObserver(func(info GrokRunInfo) {
		events <- info
	})
	defer SetGrokRunObserver(nil)

	runner, err := NewTestingRunner(`
grok(_, "%{NOTSPACE:client_ip} %{NOTSPACE:http_ident} %{NOTSPACE:http_auth} \\[%{HTTPDATE:time}\\] \"%{DATA:http_method} %{GREEDYDATA:http_url} HTTP/%{NUMBER:http_version}\" %{INT:status_code} %{INT:bytes}")
`)
	if err != nil {
		t.Fatal(err)
	}

	pt := ptinput.NewPlPt(
		point.Logging, "test", nil,
		map[string]any{"message": `127.0.0.1 - - [21/Jul/2021:14:14:38 +0800] "GET /?1 HTTP/1.1" 200 2178`},
		time.Now())
	if errR := runScript(runner, pt); errR != nil {
		t.Fatal(errR)
	}

	select {
	case info := <-events:
		if info.ScriptName != "default.p" {
			t.Fatalf("script name = %q", info.ScriptName)
		}
		if info.Line <= 0 || info.Column <= 0 {
			t.Fatalf("expected positive source position, got line=%d column=%d", info.Line, info.Column)
		}
		if info.PatternHash == 0 {
			t.Fatal("expected pattern hash")
		}
		if info.Path != "lazy_dfa" {
			t.Fatalf("expected lazy_dfa path, got %q", info.Path)
		}
		if info.FallbackReason != "none" {
			t.Fatalf("expected none fallback reason, got %q", info.FallbackReason)
		}
		if info.WorkUnits != 0 {
			t.Fatalf("expected zero work units on pure regexp path, got %d", info.WorkUnits)
		}
		if info.Cost <= 0 {
			t.Fatalf("expected positive cost, got %s", info.Cost)
		}
		if !info.Matched {
			t.Fatal("expected Matched=true on matching grok run")
		}
		if info.InputBytes == 0 {
			t.Fatal("expected positive InputBytes")
		}
	default:
		t.Fatal("expected grok observer event")
	}
}

func TestGrokRunObserverPanicDoesNotBreakGrok(t *testing.T) {
	SetGrokRunObserver(func(info GrokRunInfo) {
		panic("observer panic")
	})
	defer SetGrokRunObserver(nil)

	runner, err := NewTestingRunner(`
grok(_, "%{NOTSPACE:client_ip} %{NOTSPACE:http_ident} %{NOTSPACE:http_auth} \\[%{HTTPDATE:time}\\] \"%{DATA:http_method} %{GREEDYDATA:http_url} HTTP/%{NUMBER:http_version}\" %{INT:status_code} %{INT:bytes}")
`)
	if err != nil {
		t.Fatal(err)
	}

	pt := ptinput.NewPlPt(
		point.Logging, "test", nil,
		map[string]any{"message": `127.0.0.1 - - [21/Jul/2021:14:14:38 +0800] "GET /?1 HTTP/1.1" 200 2178`},
		time.Now())
	if errR := runScript(runner, pt); errR != nil {
		t.Fatal(errR)
	}

	v, _, err := pt.Get("client_ip")
	if err != nil || v != "127.0.0.1" {
		t.Fatalf("expected grok output after observer panic, got value=%#v err=%v", v, err)
	}
}

func TestGrokFastPathCompatibility(t *testing.T) {
	cases := []struct {
		name, pl, in string
		outkey       string
		expected     interface{}
	}{
		{
			name: "inverse_space_class_captures_whole_line_without_trim",
			in:   " not_space ",
			pl: `add_pattern("ANY", "[\\s\\S]*")
grok(_, "%{ANY:item}", false)`,
			outkey:   "item",
			expected: " not_space ",
		},
		{
			name: "inverse_space_class_captures_multiline",
			in:   "line1\nline2",
			pl: `add_pattern("ANY", "[\\s\\S]*")
grok(_, "%{ANY:item}", false)`,
			outkey:   "item",
			expected: "line1\nline2",
		},
		{
			name: "inverse_digit_class_preserves_punctuation_and_space",
			in:   "abc- ",
			pl: `add_pattern("NONDIGITS", "[\\D]*")
grok(_, "%{NONDIGITS:item}", false)`,
			outkey:   "item",
			expected: "abc- ",
		},
		{
			name: "inverse_word_class_before_literal",
			in:   " -\tword",
			pl: `add_pattern("NONWORDS", "[\\W]+")
grok(_, "^%{NONWORDS:item}word$", false)`,
			outkey:   "item",
			expected: " -\t",
		},
		{
			name: "dot_all_style_class_between_literals",
			in:   "prefix: a:b :suffix",
			pl: `add_pattern("ANY", "[\\s\\S]*")
grok(_, "^prefix:%{ANY:item}:suffix$")`,
			outkey:   "item",
			expected: "a:b",
		},
		{
			name:     "greedydata_keeps_text_before_following_literal",
			in:       "prefix=alpha beta suffix=ok",
			pl:       `grok(_, "^prefix=%{GREEDYDATA:item} suffix=%{WORD:tail}$")`,
			outkey:   "item",
			expected: "alpha beta",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner, err := NewTestingRunner(tc.pl)
			if err != nil {
				t.Fatal(err)
			}

			pt := ptinput.NewPlPt(
				point.Logging, "test", nil, map[string]any{"message": tc.in}, time.Now())
			if errR := runScript(runner, pt); errR != nil {
				t.Fatal(errR.Error())
			}

			v, _, err := pt.Get(tc.outkey)
			if err != nil {
				t.Fatal(err)
			}
			tu.Equals(t, tc.expected, v)
		})
	}
}

func TestGrokInputSizeGuardLegacyVMParity(t *testing.T) {
	const script = `ok = grok(_, "^%{WORD:head}"); add_key(matched, ok)`

	t.Run("exact_cap_succeeds", func(t *testing.T) {
		msg := "hello " + strings.Repeat("a", maxGrokInputBytes-len("hello "))
		require.Equal(t, maxGrokInputBytes, len(msg))

		legErr, vmErr, ptLeg, ptVM := runLegacyAndVM(t, script, map[string]any{"message": msg}, nil)
		require.NoError(t, legErr)
		require.NoError(t, vmErr)
		assert.Equal(t, "hello", ptLeg.Fields()["head"])
		assert.Equal(t, "hello", ptVM.Fields()["head"])
		assert.Equal(t, true, ptLeg.Fields()["matched"])
		assert.Equal(t, true, ptVM.Fields()["matched"])
	})

	t.Run("cap_plus_one_rejected_identically", func(t *testing.T) {
		msg := "hello " + strings.Repeat("a", maxGrokInputBytes-len("hello ")+1)
		require.Equal(t, maxGrokInputBytes+1, len(msg))

		legErr, vmErr, ptLeg, ptVM := runLegacyAndVM(t, script, map[string]any{"message": msg}, nil)
		require.Error(t, legErr)
		require.Error(t, vmErr)
		assert.Contains(t, legErr.Error(), "grok input exceeds max size")
		assert.Contains(t, vmErr.Error(), "grok input exceeds max size")
		assert.Nil(t, ptLeg.Fields()["head"])
		assert.Nil(t, ptVM.Fields()["head"])
	})

	t.Run("huge_20mib_blob_aborts_immediately", func(t *testing.T) {
		blob := strings.Repeat("unmatched-log-blob ", (20<<20)/len("unmatched-log-blob ")+1)
		start := time.Now()
		legErr, vmErr, _, _ := runLegacyAndVM(t, `grok(_, "%{COMMONAPACHELOG}")`, map[string]any{"message": blob}, nil)
		assert.Less(t, time.Since(start), 2*time.Second)
		require.Error(t, legErr)
		require.Error(t, vmErr)
		assert.Contains(t, legErr.Error(), "grok input exceeds max size")
		assert.Contains(t, vmErr.Error(), "grok input exceeds max size")
	})
}

func TestGrokZeroCaptureAndObserverParity(t *testing.T) {
	t.Run("zero_capture_match_and_mismatch_parity", func(t *testing.T) {
		const script = `ok = grok(_, "hello [0-9]+"); add_key(matched, ok)`
		for _, tc := range []struct {
			msg  string
			want bool
		}{
			{"prefix hello 42 suffix", true},
			{"no match here", false},
		} {
			legErr, vmErr, ptLeg, ptVM := runLegacyAndVM(t, script, map[string]any{"message": tc.msg}, nil)
			require.NoError(t, legErr)
			require.NoError(t, vmErr)
			assert.Equal(t, tc.want, ptLeg.Fields()["matched"])
			assert.Equal(t, tc.want, ptVM.Fields()["matched"])
		}
	})

	t.Run("observer_reports_match_mismatch_and_oversized_on_both_backends", func(t *testing.T) {
		var events []GrokRunInfo
		SetGrokRunObserver(func(info GrokRunInfo) {
			events = append(events, info)
		})
		defer SetGrokRunObserver(nil)

		const script = `ok = grok(_, "^%{WORD:w} %{INT:n:int}$"); add_key(matched, ok)`

		// Match on both Legacy and VM
		legErr, vmErr, _, _ := runLegacyAndVM(t, script, map[string]any{"message": "abc 123"}, nil)
		require.NoError(t, legErr)
		require.NoError(t, vmErr)
		require.Len(t, events, 2)
		for _, ev := range events {
			assert.True(t, ev.Matched)
			assert.Equal(t, len("abc 123"), ev.InputBytes)
			assert.Equal(t, "none", ev.FallbackReason)
			assert.NotZero(t, ev.PatternHash)
		}

		// Mismatch on both Legacy and VM
		events = events[:0]
		legErr, vmErr, _, _ = runLegacyAndVM(t, script, map[string]any{"message": "nope"}, nil)
		require.NoError(t, legErr)
		require.NoError(t, vmErr)
		require.Len(t, events, 2)
		for _, ev := range events {
			assert.False(t, ev.Matched)
			assert.Equal(t, len("nope"), ev.InputBytes)
			assert.Equal(t, "none", ev.FallbackReason)
			assert.NotZero(t, ev.PatternHash)
		}

		// Oversized rejection on both Legacy and VM
		events = events[:0]
		over := strings.Repeat("x", maxGrokInputBytes+1)
		legErr, vmErr, _, _ = runLegacyAndVM(t, script, map[string]any{"message": over}, nil)
		require.Error(t, legErr)
		require.Error(t, vmErr)
		require.Len(t, events, 2)
		for _, ev := range events {
			assert.False(t, ev.Matched)
			assert.Equal(t, maxGrokInputBytes+1, ev.InputBytes)
			assert.Equal(t, "input_too_large", ev.FallbackReason)
			assert.NotZero(t, ev.PatternHash)
		}
	})

	t.Run("slow_grok_observer_threshold_and_clear", func(t *testing.T) {
		var count int
		SetSlowGrokObserver(time.Hour, func(info GrokRunInfo) {
			count++
		})
		defer SetGrokRunObserver(nil)

		legErr, vmErr, _, _ := runLegacyAndVM(t, `grok(_, "%{WORD:w}")`, map[string]any{"message": "fast"}, nil)
		require.NoError(t, legErr)
		require.NoError(t, vmErr)
		assert.Equal(t, 0, count, "fast run must not fire slow observer")

		SetSlowGrokObserver(0, func(info GrokRunInfo) {
			count++
		})
		legErr, vmErr, _, _ = runLegacyAndVM(t, `grok(_, "%{WORD:w}")`, map[string]any{"message": "fast"}, nil)
		require.NoError(t, legErr)
		require.NoError(t, vmErr)
		assert.Equal(t, 2, count)

		SetSlowGrokObserver(time.Millisecond, nil)
		assert.Nil(t, currentGrokRunObserver(), "nil observer must clear pointer completely")
	})
}

func TestGrokRunEachTypedDuplicateAndTrimLegacyVMParity(t *testing.T) {
	cases := []struct {
		name   string
		script string
		msg    string
		checks map[string]any
	}{
		{
			name:   "all_typed_kinds_and_invalid_parses",
			script: `ok = grok(_, "^%{INT:i:int} %{NUMBER:f:float} %{WORD:b:bool} %{WORD:s:str} %{WORD:bad_i:int} %{WORD:bad_f:float} %{WORD:bad_b:bool}$"); add_key(matched, ok)`,
			msg:    "42 3.25 true hello nope nope nope",
			checks: map[string]any{
				"matched": true,
				"i":       int64(42),
				"f":       float64(3.25),
				"b":       true,
				"s":       "hello",
				"bad_i":   int64(0),
				"bad_f":   float64(0),
				"bad_b":   false,
			},
		},
		{
			name:   "optional_unmatched_typed_group",
			script: `ok = grok(_, "^%{WORD:k}(?:=%{INT:opt_n:int})?$"); add_key(matched, ok)`,
			msg:    "onlykey",
			checks: map[string]any{
				"matched": true,
				"k":       "onlykey",
				"opt_n":   int64(0),
			},
		},
		{
			name:   "duplicate_capture_names_untyped",
			script: `ok = grok(_, "^(?:a=(?P<val>[a-z]+)|b=(?P<val>[0-9]+))$"); add_key(matched, ok)`,
			msg:    "b=987",
			checks: map[string]any{
				"matched": true,
				"val":     "987",
			},
		},
		{
			name:   "duplicate_capture_names_untyped_branch1",
			script: `ok = grok(_, "^(?:a=(?P<val>[a-z]+)|b=(?P<val>[0-9]+))$"); add_key(matched, ok)`,
			msg:    "a=hello",
			checks: map[string]any{
				"matched": true,
				"val":     "hello",
			},
		},
		{
			name:   "duplicate_capture_names_typed",
			script: `ok = grok(_, "^(?:a=%{WORD:val}|b=%{INT:val:int})$"); add_key(matched, ok)`,
			msg:    "b=987",
			checks: map[string]any{
				"matched": true,
				"val":     int64(987),
			},
		},
		{
			name:   "duplicate_capture_names_typed_branch1",
			script: `ok = grok(_, "^(?:a=%{INT:val:int}|b=%{INT:val:int})$"); add_key(matched, ok)`,
			msg:    "a=123",
			checks: map[string]any{
				"matched": true,
				"val":     int64(123),
			},
		},
		{
			name:   "trim_space_false_vs_true_typed",
			script: `ok = grok(_, "^%{DATA:raw}\\|%{DATA:num:int}$", false); add_key(matched, ok)`,
			msg:    " pad | 7 ",
			checks: map[string]any{
				"matched": true,
				"raw":     " pad ",
				"num":     int64(0), // untrimmed " 7 " fails ParseInt -> 0 identically on Legacy & VM
			},
		},
		{
			name:   "trim_space_true_typed",
			script: `ok = grok(_, "^%{DATA:raw}\\|%{DATA:num:int}$", true); add_key(matched, ok)`,
			msg:    " pad | 7 ",
			checks: map[string]any{
				"matched": true,
				"raw":     "pad",
				"num":     int64(7),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			legErr, vmErr, ptLeg, ptVM := runLegacyAndVM(t, tc.script, map[string]any{"message": tc.msg}, nil)
			require.NoError(t, legErr)
			require.NoError(t, vmErr)
			assert.Equal(t, ptLeg.Fields(), ptVM.Fields())
			for k, want := range tc.checks {
				assert.Equal(t, want, ptLeg.Fields()[k], "legacy key=%s", k)
				assert.Equal(t, want, ptVM.Fields()[k], "vm key=%s", k)
			}
		})
	}
}
