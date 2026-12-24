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
