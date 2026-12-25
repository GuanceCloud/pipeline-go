// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package iploc

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ip2location/ip2location-go"
	"github.com/stretchr/testify/assert"
)

var iplocationMockResult ip2location.IP2Locationrecord

type mockDB struct {
	closed int
}

func (db *mockDB) Get_all(ip string) (ip2location.IP2Locationrecord, error) { //nolint:stylecheck
	return iplocationMockResult, nil
}

func (db *mockDB) Close() error {
	db.closed++
	return nil
}

var mockOpenDB = func(f string) (DB, error) {
	return &mockDB{}, nil
}

func TestIPloc(t *testing.T) {
	openDB = mockOpenDB
	iplocInstance := &IPloc{}
	datadir, err := os.MkdirTemp(os.TempDir(), "iploc")
	if err != nil {
		t.Fatalf("tmp dir create error")
	}
	defer os.RemoveAll(datadir) //nolint:errcheck
	iplocFile := "ip.bin"
	ispFile := "isp.txt"

	iplocDir := filepath.Join(datadir, "ipdb/iploc")
	err = os.MkdirAll(iplocDir, os.ModePerm)
	if err != nil {
		l.Fatal(err)
	}

	err = os.WriteFile(filepath.Join(iplocDir, iplocFile), []byte(""), fs.ModePerm)
	if err != nil {
		t.Fatalf("iploc file create errror")
	}

	err = os.WriteFile(filepath.Join(iplocDir, ispFile), []byte("221.0.0.0/13 unicom"), fs.ModePerm)
	if err != nil {
		t.Fatalf("isp file create errror")
	}

	iplocInstance.Init(datadir, map[string]string{"isp_file": ispFile, "iploc_file": iplocFile})

	t.Run("SearchIsp", func(t *testing.T) {
		assert.Equal(t, "unicom", iplocInstance.SearchIsp("221.0.0.0"))
		assert.Equal(t, "unknown", iplocInstance.SearchIsp("0.0.0.0"))
	})

	t.Run("Geo", func(t *testing.T) {
		iplocationMockResult = ip2location.IP2Locationrecord{Country_short: "CN", City: ErrInvalidIP, Region: ErrInvalidIP}
		ipInfo, err := iplocInstance.Geo("0.0.0.0")
		assert.NoError(t, err)
		assert.Equal(t, "CN", ipInfo.Country)
		assert.Equal(t, "unknown", ipInfo.City)

		backDB := iplocInstance.db
		iplocInstance.db = nil
		_, err = iplocInstance.Geo("0.0.0.0")

		assert.NoError(t, err)

		iplocInstance.db = backDB
	})

	t.Run("Close", func(t *testing.T) {
		var nilLoc *IPloc
		assert.NoError(t, nilLoc.Close())

		mdb := &mockDB{}
		loc := &IPloc{db: mdb}
		assert.NoError(t, loc.Close())
		assert.Equal(t, 1, mdb.closed)
		assert.Nil(t, loc.db)

		// Idempotent second close.
		assert.NoError(t, loc.Close())
		assert.Equal(t, 1, mdb.closed)
	})
}

func TestIPlocLongestPrefixMatch(t *testing.T) {
	datadir := t.TempDir()
	ispFile := filepath.Join(datadir, "ip2isp.txt")
	content := strings.Join([]string{
		"10.0.0.0/8 isp_8",
		"10.1.0.0/16 isp_16",
		"10.1.2.0/24 isp_24",
		"10.1.2.3/32 isp_32",
		"221.0.0.0/13 unicom",
	}, "\n")
	assert.NoError(t, os.WriteFile(ispFile, []byte(content), 0o600))

	inst := NewIPLoc(datadir, nil)
	assert.Equal(t, "isp_32", inst.SearchIsp("10.1.2.3"))
	assert.Equal(t, "isp_24", inst.SearchIsp("10.1.2.99"))
	assert.Equal(t, "isp_16", inst.SearchIsp("10.1.9.1"))
	assert.Equal(t, "isp_8", inst.SearchIsp("10.9.9.9"))
	assert.Equal(t, "unicom", inst.SearchIsp("221.7.255.254"))
	assert.Equal(t, "unknown", inst.SearchIsp("192.168.1.1"))
	assert.Equal(t, "unknown", inst.SearchIsp("not-an-ip"))
	assert.Equal(t, "unknown", inst.SearchIsp("2001:db8::1"))
}

var benchIspSink string

func BenchmarkIPlocSearchIsp(b *testing.B) {
	datadir := b.TempDir()
	var sb strings.Builder
	for i := 1; i <= 200; i++ {
		fmt.Fprintf(&sb, "10.%d.0.0/16 isp_%d\n", i, i)
		fmt.Fprintf(&sb, "172.16.%d.0/24 isp24_%d\n", i, i)
	}
	sb.WriteString("221.0.0.0/13 unicom\n")
	if err := os.WriteFile(filepath.Join(datadir, "ip2isp.txt"), []byte(sb.String()), 0o600); err != nil {
		b.Fatal(err)
	}

	inst := NewIPLoc(datadir, nil)

	b.Run("hit_slash24", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			benchIspSink = inst.SearchIsp("172.16.42.99")
		}
	})

	b.Run("hit_slash13", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			benchIspSink = inst.SearchIsp("221.1.2.3")
		}
	})

	b.Run("miss", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			benchIspSink = inst.SearchIsp("198.51.100.42")
		}
	})
}
