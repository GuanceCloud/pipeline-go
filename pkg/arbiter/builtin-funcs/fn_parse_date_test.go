// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"testing"
	"time"
)

func TestParseDate(t *testing.T) {
	cases := []ProgCase{}
	cases = append(cases, cParseDate.Progs...)
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			runCase(t, tc)
		})
	}
}

func TestFixedOffsetsAndEpoch(t *testing.T) {
	summer := time.Date(2024, 7, 1, 12, 0, 0, 0, time.UTC)
	for zone, offset := range map[string]int{"UTC": 0, "CST": 480, "+0": 0, "-8": -480, "-5": -300, "+1": 60, "+5:45": 345, "-3:30": -210} {
		got, err := TimestampHandle("01 Jul 2024 12:00:00.000", zone)
		want := summer.Add(-time.Duration(offset) * time.Minute).UnixNano()
		if err != nil || got != want {
			t.Errorf("%s: got %d, %v, want %d", zone, got, err, want)
		}
	}
	for _, sec := range []int64{-1, 0} {
		got, err := TimestampHandle(time.Unix(sec, 0).UTC().Format("2006/01/02 - 15:04:05"), "UTC")
		if err != nil || got != sec*1e9 {
			t.Errorf("seconds %d: got %d, %v", sec, got, err)
		}
	}
}
