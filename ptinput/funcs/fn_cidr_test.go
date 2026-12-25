// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	tu "github.com/GuanceCloud/cliutils/testutil"
	"github.com/GuanceCloud/pipeline-go/ptinput"
)

func TestCIDR(t *testing.T) {
	cases := []struct {
		name     string
		outKey   string
		pl, in   string
		expected interface{}
		fail     bool
	}{
		{
			name: "ipv4_contains",
			pl: `ip = "192.0.2.233"
			if cidr(ip, "192.0.2.1/24") {
				add_key(ip_prefix, "192.0.2.1/24")
			}`,
			in:       ``,
			outKey:   "ip_prefix",
			expected: "192.0.2.1/24",
			fail:     false,
		},
		{
			name: "ipv4_not_contains",
			pl: `ip = "192.0.2.233"
			if cidr(ip, "192.0.1.1/24") {
				add_key(ip_prefix, "192.0.1.1/24")
			}`,
			in:     ``,
			outKey: "ip_prefix",
			fail:   false,
		},
		{
			name: "ipv4_call_expr",
			pl: `pt_kvs_set("ip", "192.0.2.233")
			if cidr(pt_kvs_get("ip"), "192.0.2.0/24") {
				add_key(ip_prefix, "matched")
			}`,
			in:       ``,
			outKey:   "ip_prefix",
			expected: "matched",
			fail:     false,
		},
		{
			name: "non_string_var_returns_false",
			pl: `ip = 12345
			if cidr(ip, "192.0.2.0/24") {
				add_key(ip_prefix, "bad")
			}`,
			in:     ``,
			outKey: "ip_prefix",
			fail:   false,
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
			v, _, _ := pt.Get(tc.outKey)
			tu.Equals(t, tc.expected, v)
			t.Logf("[%d] PASS", idx)
		})
	}
}

func TestCIDRStaticInvalidAndDynamic(t *testing.T) {
	t.Run("static-invalid-cidr-returns-false", func(t *testing.T) {
		runner, err := NewTestingRunner(`
ip = "192.0.2.1"
add_key("hit", cidr(ip, "not-a-cidr"))
`)
		if err != nil {
			t.Fatal(err)
		}
		pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": ""}, time.Now())
		if errR := runScript(runner, pt); errR != nil {
			t.Fatal(errR)
		}
		v, _, _ := pt.Get("hit")
		tu.Equals(t, false, v)
	})

	t.Run("dynamic-cidr-variable", func(t *testing.T) {
		runner, err := NewTestingRunner(`
ip = "192.0.2.10"
mask = "192.0.2.0/24"
add_key("hit", cidr(ip, mask))
`)
		if err != nil {
			t.Fatal(err)
		}
		pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": ""}, time.Now())
		if errR := runScript(runner, pt); errR != nil {
			t.Fatal(errR)
		}
		v, _, _ := pt.Get("hit")
		tu.Equals(t, true, v)
	})
}
