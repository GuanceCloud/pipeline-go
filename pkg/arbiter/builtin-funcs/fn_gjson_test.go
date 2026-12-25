// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import "testing"

func TestGJSON(t *testing.T) {
	cases := []ProgCase{}
	cases = append(cases, cGJSON.Progs...)
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			runCase(t, tc)
		})
	}
}

func TestGJSONMissingInvalidAndNull(t *testing.T) {
	runCase(t, ProgCase{
		Name: "gjson_status",
		Script: `v, ok = gjson("{}", "missing")
printf("%s %v ", value_type(v), ok)
v, ok = gjson('''{"x":1''', "x")
printf("%s %v ", value_type(v), ok)
v, ok = gjson('''{"x":null}''', "x")
printf("%s %v", value_type(v), ok)`,
		Stdout: "nil false nil false nil true",
	})
}
