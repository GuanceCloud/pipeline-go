// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"
	"sync"
	T "testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestTimestampHandle(t *T.T) {
	t.Run("test-tz+0", func(t *T.T) {
		for i := 1970; i < 1980; i++ {
			x := fmt.Sprintf("Thu Jan 16 10:05:19 %d", i)
			ts, err := TimestampHandle(x, "+0")

			assert.NoError(t, err)

			t.Logf("%s : %v", x, time.Unix(0, ts))
		}
	})

	t.Run("fixed-numeric-offsets-no-dst-shift", func(t *T.T) {
		cases := []struct {
			tzStr      string
			wantOffset int
		}{
			{"UTC", 0},
			{"CST", 8 * 3600},
			{"+0", 0},
			{"-8", -8 * 3600},
			{"-5", -5 * 3600},
			{"+1", 1 * 3600},
			{"+8", 8 * 3600},
			{"+5:30", 5*3600 + 30*60},
		}

		// Check both winter (Jan) and summer (Jul) to ensure zero DST shift.
		for _, tc := range cases {
			for _, dateStr := range []string{"2024-01-15 12:00:00", "2024-07-15 12:00:00"} {
				ts, err := TimestampHandle(dateStr, tc.tzStr)
				assert.NoError(t, err)

				wantTime, err := time.ParseInLocation("2006-01-02 15:04:05", dateStr, time.FixedZone("fixed", tc.wantOffset))
				assert.NoError(t, err)
				assert.Equal(t, wantTime.UnixNano(), ts, "tz=%s date=%s", tc.tzStr, dateStr)

				loc, err := tz(tc.tzStr)
				assert.NoError(t, err)
				_, actualOff := wantTime.In(loc).Zone()
				assert.Equal(t, tc.wantOffset, actualOff, "tz(%q) offset mismatch for %s", tc.tzStr, dateStr)
			}
		}
	})

	t.Run("epoch-and-pre-epoch", func(t *T.T) {
		for _, sec := range []int64{-1, 0} {
			instant := time.Unix(sec, 0).UTC()
			for _, layout := range []string{time.RFC3339, "2006/01/02 - 15:04:05"} {
				got, err := TimestampHandle(instant.Format(layout), "UTC")
				assert.NoError(t, err)
				assert.Equal(t, instant.UnixNano(), got)
			}
		}
	})

	t.Run("iso8601-fastpath-and-edge-cases", func(t *T.T) {
		locSH, err := time.LoadLocation("Asia/Shanghai")
		assert.NoError(t, err)

		cases := []struct {
			val  string
			tz   string
			want int64
		}{
			{
				val:  "2017-12-29T12:33:33.095243Z",
				tz:   "",
				want: time.Date(2017, 12, 29, 12, 33, 33, 95243000, time.UTC).UnixNano(),
			},
			{
				val:  "2021-12-02T11:55:43+08:00",
				tz:   "",
				want: time.Date(2021, 12, 2, 3, 55, 43, 0, time.UTC).UnixNano(),
			},
			{
				val:  "2021-12-02T11:55:43-0500",
				tz:   "",
				want: time.Date(2021, 12, 2, 16, 55, 43, 0, time.UTC).UnixNano(),
			},
			{
				val:  "2021-12-02 11:55:43",
				tz:   "Asia/Shanghai",
				want: time.Date(2021, 12, 2, 11, 55, 43, 0, locSH).UnixNano(),
			},
			{
				val:  "2021-12-02 11:55:43,212",
				tz:   "Asia/Shanghai",
				want: time.Date(2021, 12, 2, 11, 55, 43, 212000000, locSH).UnixNano(),
			},
			{
				val:  "2021-12-02 11:55:34.000 UTC",
				tz:   "Asia/Shanghai",
				want: time.Date(2021, 12, 2, 11, 55, 34, 0, locSH).UnixNano(),
			},
		}

		for _, tc := range cases {
			got, err := TimestampHandle(tc.val, tc.tz)
			assert.NoError(t, err, tc.val)
			assert.Equal(t, tc.want, got, tc.val)
		}

		// Invalid calendar dates must not roll over silently.
		_, ok := parseFastISO8601("2021-02-29T00:00:00Z", time.UTC)
		assert.False(t, ok)
		_, ok = parseFastISO8601("2020-02-29T00:00:00Z", time.UTC)
		assert.True(t, ok)

		// Invalid timezone must still fail even when value has Z.
		_, err = TimestampHandle("2017-12-29T12:33:33Z", "+99")
		assert.Error(t, err)
	})

	t.Run("concurrent-timestamp-handle", func(t *T.T) {
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 200; j++ {
					ts, err := TimestampHandle("2017-12-29T12:33:33.095243Z", "Asia/Shanghai")
					assert.NoError(t, err)
					assert.Equal(t, int64(1514550813095243000), ts)
				}
			}()
		}
		wg.Wait()
	})
}
