// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package saferegexp

import (
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func measureTotalAlloc(fn func()) uint64 {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	if after.TotalAlloc < before.TotalAlloc {
		return 0
	}
	return after.TotalAlloc - before.TotalAlloc
}

func TestBoundedReplaceStdlibParityMatrix(t *testing.T) {
	patterns := []string{
		``,
		`a*`,
		`(a*)`,
		`(a|)`,
		`(?P<foo>a)(b)(c)`,
		`(?P<x>a)|(?P<x>b)`,
		`(\w+)=(\d+)`,
		`^(\w+)`,
		`(?m)^(\w+)`,
		`\A(a+)`,
		`\b(\w+)\b`,
		`\B(b)\B`,
		`(a+)$`,
		`(?m)(a*)$`,
		`(\p{Han})`,
	}
	inputs := []string{
		"",
		"a",
		"ab",
		"abc",
		"aaabbb",
		"a=1 b=2 c=3",
		"foo\nbar\nbaz",
		"a\na",
		"xby b xb",
		"你好",
		"a你b好c",
	}
	templates := []string{
		"",
		"X",
		"$",
		"$$",
		"XY",
		"$0",
		"${0}",
		"$0X",
		"$1",
		"${1}",
		"$1:$2:$3",
		"$foo-$x-$1-$2",
		"${foo}:${x}:${1}",
		"$é",
		"${é}",
		"$foo$é$2",
		"$1a",
		"${1}a",
		"$01",
		"$99",
		"${",
		"${}",
		"${foo",
		"${foo$1",
		"${a$1}",
		"${a$0}",
		"$-1",
		"$ ",
		"pre$0mid$1post$$",
	}

	for _, pat := range patterns {
		re := regexp.MustCompile(pat)
		for _, src := range inputs {
			for _, repl := range templates {
				want := re.ReplaceAllString(src, repl)
				got, ok := BoundedReplaceAllString(re, src, repl, DefaultMaxReplaceOutputBytes)
				require.True(t, ok, "pat=%q src=%q repl=%q", pat, src, repl)
				if got != want {
					t.Fatalf("parity mismatch pat=%q src=%q repl=%q: got=%q want=%q", pat, src, repl, got, want)
				}

				// Verify exact boundary enforcement (cap == len(want) succeeds, cap == len(want)-1 fails).
				gotExact, okExact := BoundedReplaceAllString(re, src, repl, len(want))
				require.True(t, okExact, "exact cap failed pat=%q src=%q repl=%q cap=%d", pat, src, repl, len(want))
				assert.Equal(t, want, gotExact)
				if len(want) > 0 {
					_, okUnder := BoundedReplaceAllString(re, src, repl, len(want)-1)
					assert.False(t, okUnder, "cap-1 must reject pat=%q src=%q repl=%q cap=%d", pat, src, repl, len(want)-1)
				}
			}
		}
	}
}

func TestBoundedReplaceAnchoredMultiChunkParity(t *testing.T) {
	// Exceed probeLimit (> 18,724 matches for 1 capture group) on an anchored
	// subexpression regex while staying well within the 16 MiB output cap.
	re := regexp.MustCompile(`\b(a)`)
	src := strings.Repeat("a ", 25000)
	repl := "$1!"
	want := re.ReplaceAllString(src, repl)
	got, ok := BoundedReplaceAllString(re, src, repl, DefaultMaxReplaceOutputBytes)
	require.True(t, ok)
	assert.Equal(t, want, got)
}

func TestBoundedReplaceAdversarialMemoryAndCPUBounds(t *testing.T) {
	t.Run("brace_bypass_dollar_zero_bomb", func(t *testing.T) {
		// Regression: "${x$0$0...$0}" previously bypassed expandStringWithinLimit
		// and allocated ~1 GiB via stdlib ExpandString in a single shot.
		re := regexp.MustCompile(".*")
		src := strings.Repeat("a", 1<<20)
		repl := "${x" + strings.Repeat("$0", 1000) + "}"

		var ok bool
		alloc := measureTotalAlloc(func() {
			_, ok = BoundedReplaceAllString(re, src, repl, DefaultMaxReplaceOutputBytes)
		})
		assert.False(t, ok)
		assert.Less(t, alloc, uint64(4<<20), "brace-wrapped $0 bomb must reject with minimal alloc")
	})

	t.Run("zero_width_dollar_zero_no_index_table_bomb", func(t *testing.T) {
		// Previously allocated ~670 MiB on 4 MiB input via FindAllStringSubmatchIndex.
		// Under -race, Go's sync.Pool intentionally drops pooled regexp.machine objects,
		// inflating TotalAlloc and runtime on multi-million-match loops; keep full 16 MiB
		// TotalAlloc assertions in normal mode and scale cap proportionally under -race.
		capBytes := DefaultMaxReplaceOutputBytes
		srcLen := 4 << 20
		overLen := 9 << 20
		if raceDetectorEnabled {
			capBytes = 512 << 10
			srcLen = 128 << 10
			overLen = 280 << 10
		}

		re := regexp.MustCompile("")
		src := strings.Repeat("a", srcLen)

		var got string
		var ok bool
		alloc := measureTotalAlloc(func() {
			got, ok = BoundedReplaceAllString(re, src, "${0}X", capBytes)
		})
		require.True(t, ok)
		assert.Equal(t, 2*len(src)+1, len(got))
		if !raceDetectorEnabled {
			assert.Less(t, alloc, uint64(64<<20), "zero-width ${0}X must stream without 670 MiB index table")
		}

		// > capBytes/2 input expands past capBytes and must reject.
		srcOver := strings.Repeat("a", overLen)
		allocOver := measureTotalAlloc(func() {
			_, ok = BoundedReplaceAllString(re, srcOver, "${0}X", capBytes)
		})
		assert.False(t, ok)
		if !raceDetectorEnabled {
			assert.Less(t, allocOver, uint64(128<<20))
		}
	})

	t.Run("ten_empty_groups_zero_width_no_index_table_bomb", func(t *testing.T) {
		// Previously allocated >300 MiB for 1 MiB input via FindAllStringSubmatchIndex.
		capBytes := DefaultMaxReplaceOutputBytes
		srcLen := 1 << 20
		subLen := 1 << 18
		if raceDetectorEnabled {
			capBytes = 512 << 10
			srcLen = 64 << 10
			subLen = 16 << 10
		}

		re := regexp.MustCompile("()()()()()()()()()()")
		src := strings.Repeat("a", srcLen)

		var ok bool
		alloc := measureTotalAlloc(func() {
			_, ok = BoundedReplaceAllString(re, src, "${0}X", capBytes)
		})
		assert.True(t, ok)
		if !raceDetectorEnabled {
			assert.Less(t, alloc, uint64(24<<20))
		}

		// Referencing ${1} on 10 empty groups exceeding capBytes streams without
		// building a multi-hundred-MiB [][]int table.
		srcSub := strings.Repeat("a", subLen)
		allocSub := measureTotalAlloc(func() {
			_, ok = BoundedReplaceAllString(re, srcSub, "${1}"+strings.Repeat("X", 100), capBytes)
		})
		assert.False(t, ok)
		if !raceDetectorEnabled {
			assert.Less(t, allocSub, uint64(128<<20))
		}
	})

	t.Run("oversized_static_template_zero_width_rejected_without_alloc", func(t *testing.T) {
		// Previously allocated 20 MiB via re.ExpandString when matchLen == 0.
		re := regexp.MustCompile("")
		repl := strings.Repeat("A", 20<<20) + "$0"

		var ok bool
		alloc := measureTotalAlloc(func() {
			_, ok = BoundedReplaceAllString(re, "abc", repl, DefaultMaxReplaceOutputBytes)
		})
		assert.False(t, ok)
		assert.Less(t, alloc, uint64(1<<20))
	})

	t.Run("zero_width_15mib_literal_aborts_early", func(t *testing.T) {
		// Previously allocated ~183 MiB building a 30 MiB string before rejecting.
		capBytes := DefaultMaxReplaceOutputBytes
		srcLen := 15 << 20
		if raceDetectorEnabled {
			capBytes = 512 << 10
			srcLen = 480 << 10
		}

		re := regexp.MustCompile("")
		src := strings.Repeat("a", srcLen)

		var ok bool
		alloc := measureTotalAlloc(func() {
			_, ok = BoundedReplaceAllString(re, src, "X", capBytes)
		})
		assert.False(t, ok)
		if !raceDetectorEnabled {
			assert.Less(t, alloc, uint64(120<<20))
		}
	})

	t.Run("oversized_prefix_rejected_without_copy", func(t *testing.T) {
		// Previously allocated ~78 MiB copying 24 MiB prefix before rejecting.
		re := regexp.MustCompile("b")
		src := strings.Repeat("a", 24<<20) + "b"

		var ok bool
		alloc := measureTotalAlloc(func() {
			_, ok = BoundedReplaceAllString(re, src, "c", DefaultMaxReplaceOutputBytes)
		})
		assert.False(t, ok)
		assert.Less(t, alloc, uint64(1<<20))
	})

	t.Run("many_escaped_dollars_linear_time", func(t *testing.T) {
		// Regression guard against O(N^2) literal coalescing in template parsing.
		re := regexp.MustCompile("a")
		repl := strings.Repeat("$$", 200_000)

		start := time.Now()
		got, ok := BoundedReplaceAllString(re, "a", repl, DefaultMaxReplaceOutputBytes)
		assert.Less(t, time.Since(start), 2*time.Second)
		require.True(t, ok)
		assert.Equal(t, strings.Repeat("$", 200_000), got)
	})

	t.Run("anchored_ten_groups_index_table_bounded", func(t *testing.T) {
		re := regexp.MustCompile(`\b()()()()()()()()()()`)
		src := strings.Repeat("a ", 400_000) // 800,000 \b matches

		var ok bool
		alloc := measureTotalAlloc(func() {
			_, ok = BoundedReplaceAllString(re, src, "${1}X", DefaultMaxReplaceOutputBytes)
		})
		assert.False(t, ok)
		if !raceDetectorEnabled {
			assert.Less(t, alloc, uint64(80<<20), "anchored multi-group bomb must stay bounded")
		}
	})
}
