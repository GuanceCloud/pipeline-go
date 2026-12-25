// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package iploc

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ip2location/ip2location-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type raceMockDB struct {
	closed atomic.Bool
}

func (m *raceMockDB) Get_all(ip string) (ip2location.IP2Locationrecord, error) {
	if m.closed.Load() {
		return ip2location.IP2Locationrecord{}, os.ErrClosed
	}
	return ip2location.IP2Locationrecord{
		City:          "Hangzhou",
		Region:        "Zhejiang",
		Country_short: "CN",
	}, nil
}

func (m *raceMockDB) Close() error {
	m.closed.Store(true)
	return nil
}

func TestIPlocConcurrentGeoSearchInitCloseRace(t *testing.T) {
	dir := t.TempDir()
	ispPath := filepath.Join(dir, "ip2isp.txt")
	require.NoError(t, os.WriteFile(ispPath, []byte("1.2.3.0/24 ChinaTelecom\n"), 0o600))

	loc := &IPloc{db: &raceMockDB{}}
	require.NoError(t, loc.loadISP(ispPath))

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				rec, err := loc.Geo("1.2.3.4")
				assert.NoError(t, err)
				assert.NotNil(t, rec)
				_ = loc.SearchIsp("1.2.3.4")
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 40; j++ {
			_ = loc.loadISP(ispPath)
			if j%10 == 0 {
				_ = loc.Close()
				loc.mu.Lock()
				loc.db = &raceMockDB{}
				loc.mu.Unlock()
			}
		}
	}()

	wg.Wait()
	require.NoError(t, loc.Close())
}

type panicMockDB struct{}

func (panicMockDB) Get_all(string) (ip2location.IP2Locationrecord, error) {
	panic("simulated ip2location panic")
}

func (panicMockDB) Close() error { return nil }

func TestIPlocPanicInLookupReleasesReadLock(t *testing.T) {
	loc := &IPloc{db: panicMockDB{}}

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_, _ = loc.Geo("1.2.3.4")
	}()
	require.Equal(t, "simulated ip2location panic", recovered)

	// If GeoWithChecker leaked RLock on panic, Close() would deadlock forever.
	require.NoError(t, loc.Close())
}
