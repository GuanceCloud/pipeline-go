// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"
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
}
