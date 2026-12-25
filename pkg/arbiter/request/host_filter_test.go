package request

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHostFilte(t *testing.T) {
	cases := []struct {
		name         string
		blockdCIDRs  []string
		allowedCIDRs []string
		blockdHosts  []string
		allowedHosts []string

		addr    string
		blocked bool
	}{
		{
			name: "test",
			addr: "baidu.com:80",
		},
		{
			name:        "test1",
			addr:        "baidu.com:80",
			blockdHosts: []string{"abc.com", "baidu.com", "qq.com"},
			blocked:     true,
		},
		{
			name:         "test2",
			addr:         "baidu.com:80",
			allowedHosts: []string{"abc.com", "qq.com"},
			blocked:      true,
		},
		{
			name:         "test3",
			addr:         "baidu.com:80",
			allowedCIDRs: []string{"1.0.0.0/8"},
			blocked:      true,
		},
		{
			name:         "test4",
			addr:         "dns.alidns.com:80",
			allowedCIDRs: []string{"223.0.0.0/8", "2400::/16"},
		},
		{
			name:        "test5",
			addr:        "local.ubwbu.com:1234",
			blockdCIDRs: PrivateCIDRs(),
			blocked:     true,
		},
		{
			name:        "test6",
			addr:        "127.0.0.1:80",
			blockdCIDRs: PrivateCIDRs(),
			blocked:     true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			host, _, err := net.SplitHostPort(c.addr)
			if err != nil {
				t.Fatal(err)
			}

			f := NewHostFilter(c.blockdCIDRs, c.allowedCIDRs, c.blockdHosts, c.allowedHosts, 100, 1*time.Second)

			f.SetLookupIP(func(_ context.Context, _, host string) ([]net.IP, error) {
				switch host {
				case "baidu.com":
					return []net.IP{net.ParseIP("192.0.2.1")}, nil
				case "dns.alidns.com":
					return []net.IP{net.ParseIP("223.5.5.5"), net.ParseIP("2400::1")}, nil
				case "local.ubwbu.com":
					return []net.IP{net.ParseIP("192.168.1.2")}, nil
				default:
					t.Fatalf("unexpected lookup: %s", host)
					return nil, nil
				}
			})
			blocked, _ := f.IsBlocked(host)
			assert.Equal(t, c.blocked, blocked)
		})
	}
}

func TestPrivateAddressesSkipDNS(t *testing.T) {
	f := NewHostFilter(PrivateCIDRs(), nil, nil, nil, 0, 0)
	f.SetLookupIP(func(context.Context, string, string) ([]net.IP, error) {
		t.Fatal("IP literal sent to DNS")
		return nil, nil
	})
	for _, host := range []string{"::", "::1", "::ffff:127.0.0.1", "fc00::1", "fd12::1", "fe80::2", "0.12.3.4", "100.64.0.1", "100.127.255.255"} {
		blocked, err := f.IsBlocked(host)
		assert.True(t, blocked, host)
		assert.Error(t, err, host)
	}
	blocked, err := f.IsBlocked("2001:db8::1")
	require.NoError(t, err)
	require.False(t, blocked)
}

func TestFilteringDialerPinsAddress(t *testing.T) {
	f := NewHostFilter(PrivateCIDRs(), nil, []string{"DENY.test."}, []string{"Allow.Test.", "deny.test"}, 0, 0)
	lookups := 0
	f.SetLookupIP(func(_ context.Context, _, host string) ([]net.IP, error) {
		require.Equal(t, "allow.test", host)
		lookups++
		if lookups == 1 {
			return []net.IP{net.ParseIP("2001:db8::1")}, nil
		}
		return []net.IP{net.ParseIP("192.0.2.1"), net.ParseIP("127.0.0.1")}, nil
	})
	blocked, err := f.IsBlocked("deny.TEST")
	require.True(t, blocked)
	require.ErrorContains(t, err, "host is blocked")
	d := NewFilteringDialer(f)
	calls := 0
	stop := errors.New("dial recorded")
	d.dial = func(_ context.Context, network, addr string) (net.Conn, error) {
		calls++
		require.Equal(t, "tcp", network)
		require.Equal(t, "[2001:db8::1]:443", addr)
		return nil, stop
	}
	_, err = d.DialContext(t.Context(), "tcp", "ALLOW.TEST.:443")
	require.ErrorIs(t, err, stop)
	require.Equal(t, 1, lookups)
	_, err = d.DialContext(t.Context(), "tcp", "allow.test:443")
	require.ErrorContains(t, err, "127.0.0.1 is blocked")
	require.Equal(t, 1, calls)
}

func TestHostFilterRuleChangeDuringLookup(t *testing.T) {
	f := NewHostFilter(nil, nil, nil, nil, 2, time.Minute)
	started, release := make(chan struct{}), make(chan struct{})
	f.SetLookupIP(func(context.Context, string, string) ([]net.IP, error) {
		close(started)
		<-release
		return []net.IP{net.ParseIP("192.0.2.1")}, nil
	})
	result := make(chan bool, 1)
	go func() {
		blocked, _ := f.IsBlocked("example.test")
		result <- blocked
	}()
	<-started
	updated := make(chan struct{})
	go func() {
		f.AddBlockedHost([]string{"Example.TEST."})
		close(updated)
	}()
	select {
	case <-updated:
		close(release)
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("updating rules blocked on DNS")
	}
	require.True(t, <-result)
}

func TestConcurrentHostFilter(t *testing.T) {
	f := NewHostFilter(nil, nil, nil, nil, 2, time.Minute)
	lookup := func(context.Context, string, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("192.0.2.1")}, nil
	}
	f.SetLookupIP(lookup)
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 100 {
			f.AddAllowedHost([]string{"A.TEST.", "b.test."})
			f.AddBlockedHost([]string{"other.test"})
			f.AddAllowedCIDR([]string{"192.0.2.0/24"})
			f.AddBlockedCIDR([]string{"127.0.0.0/8"})
			f.SetLookupIP(lookup)
		}
	})
	for range 4 {
		wg.Go(func() {
			for range 100 {
				for _, host := range []string{"a.test", "b.test"} {
					blocked, err := f.IsBlocked(host)
					if blocked || err != nil {
						t.Errorf("blocked %s: %v", host, err)
						return
					}
				}
			}
		})
	}
	wg.Wait()
}
