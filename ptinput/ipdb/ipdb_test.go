// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package ipdb

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
		{
			title:       "negative ip octet",
			cidr:        "-1.0.0.0/24",
			expected:    "",
			isValidCidr: false,
		},
		{
			title:       "negative cidr length",
			cidr:        "1.0.0.0/-1",
			expected:    "",
			isValidCidr: false,
		},
		{
			title:       "cidr length > 32",
			cidr:        "1.0.0.0/33",
			expected:    "",
			isValidCidr: false,
		},
		{
			title:       "extra slash",
			cidr:        "1.0.0.0/24/8",
			expected:    "",
			isValidCidr: false,
		},
	}

	for _, item := range cases {
		t.Run(item.title, func(t *testing.T) {
			ip, err := ParseIPCIDR(item.cidr)
			if !item.isValidCidr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, item.expected, ip)
			}
		})
	}
}

func TestBuildContryCitySkipsShortRows(t *testing.T) {
	dir := t.TempDir()
	csvPath := filepath.Join(dir, "in.csv")
	outPath := filepath.Join(dir, "out.yaml")

	csvContent := "a,b,c\n" +
		"1,2,3,CN,Zhejiang,Hangzhou\n" +
		"only_one_col\n" +
		"1,2,3,-,Province,-\n"
	require.NoError(t, os.WriteFile(csvPath, []byte(csvContent), 0o600))

	// csv.Reader requires FieldsPerRecord=-1 or uniform rows unless short lines fail;
	// test uniform 3-column CSV where every row has len < 6.
	shortCSVPath := filepath.Join(dir, "short.csv")
	require.NoError(t, os.WriteFile(shortCSVPath, []byte("a,b,c\nd,e,f\n"), 0o600))
	assert.NotPanics(t, func() {
		require.NoError(t, BuildContryCity(shortCSVPath, outPath))
	})

	validCSVPath := filepath.Join(dir, "valid.csv")
	require.NoError(t, os.WriteFile(validCSVPath, []byte("1,2,3,CN,Zhejiang,Hangzhou\n"), 0o600))
	require.NoError(t, BuildContryCity(validCSVPath, outPath))
	data, err := os.ReadFile(outPath)
	require.NoError(t, err)
	assert.Contains(t, string(data), "Hangzhou")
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
