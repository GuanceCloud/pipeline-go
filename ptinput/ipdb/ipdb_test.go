// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package ipdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseIPCIDR(t *testing.T) {
	cases := []struct {
		title       string
		cidr        string
		expected    string
		isValidCidr bool
	}{
		{
			title:       "correct cidr",
			cidr:        "1.0.0.0/24",
			expected:    "000000010000000000000000",
			isValidCidr: true,
		},
		{
			title:       "correct cidr",
			cidr:        "1.0.0.0/26",
			expected:    "00000001000000000000000000",
			isValidCidr: true,
		},
		{
			title:       "invalid ip length",
			cidr:        "1.0.0.0.0/24",
			expected:    "000000010000000000000000",
			isValidCidr: false,
		},
		{
			title:       "invalid cidr",
			cidr:        "256.0.0.0/24",
			expected:    "",
			isValidCidr: false,
		},
		{
			title:       "invalid ip",
			cidr:        "a.0.0.0/24",
			expected:    "",
			isValidCidr: false,
		},
		{
			title:       "invalid mask",
			cidr:        "1.0.0.0/b",
			expected:    "",
			isValidCidr: false,
		},
	}

	for _, item := range cases {
		ip, err := ParseIPCIDR(item.cidr)
		if !item.isValidCidr {
			assert.Error(t, err)
		} else {
			assert.Equal(t, ip, item.expected)
		}
	}
}

func TestParseIPCIDRBoundsAndEdgeCases(t *testing.T) {
	bits, err := ParseIPCIDR("1.0.0.0/0")
	assert.NoError(t, err)
	assert.Equal(t, "", bits)

	bits, err = ParseIPCIDR("1.2.3.4")
	assert.NoError(t, err)
	assert.Equal(t, 32, len(bits))

	for _, invalid := range []string{
		"1.0.0.0/-1",
		"1.0.0.0/33",
		"-1.0.0.0/24",
		"1.0.0.0/24/1",
		"2001:db8::1/64",
	} {
		_, err := ParseIPCIDR(invalid)
		assert.Error(t, err, invalid)
	}
}
