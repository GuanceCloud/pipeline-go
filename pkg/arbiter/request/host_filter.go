package request

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"
)

type HostFilter struct {
	blockedCIDRs []*net.IPNet
	allowedCIDRs []*net.IPNet
	blockedHosts map[string]bool
	allowedHosts map[string]bool
	dnsCache     *TTLCache
	lookup       func(context.Context, string, string) ([]net.IP, error)
	mu           sync.RWMutex
}

type DNSRecord struct {
	key       string
	ips       []net.IP
	expiresAt time.Time
}

type TTLCache struct {
	cache    map[string]*list.Element
	lruList  *list.List
	capacity int
	ttl      time.Duration
	mu       sync.Mutex
}

func NewTTLCache(capacity int, ttl time.Duration) *TTLCache {
	return &TTLCache{
		cache:    make(map[string]*list.Element),
		lruList:  list.New(),
		capacity: capacity,
		ttl:      ttl,
	}
}

func (c *TTLCache) Get(key string) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	element, exists := c.cache[key]
	if !exists {
		return nil, false
	}

	record := element.Value.(*DNSRecord)
	if time.Now().After(record.expiresAt) {
		c.lruList.Remove(element)
		delete(c.cache, key)
		return nil, false
	}

	c.lruList.MoveToFront(element)
	return record.ips, true
}

func (c *TTLCache) Set(key string, value []net.IP) {
	if c.capacity <= 0 || c.ttl <= 0 {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if element, exists := c.cache[key]; exists {
		record := element.Value.(*DNSRecord)
		record.ips = value
		record.expiresAt = time.Now().Add(c.ttl)
		c.lruList.MoveToFront(element)
		return
	}

	if len(c.cache) >= c.capacity {
		c.removeOldest()
	}

	record := &DNSRecord{
		key:       key,
		ips:       value,
		expiresAt: time.Now().Add(c.ttl),
	}

	element := c.lruList.PushFront(record)
	c.cache[key] = element
}

func (c *TTLCache) removeOldest() {
	element := c.lruList.Back()
	if element != nil {
		c.lruList.Remove(element)
		delete(c.cache, element.Value.(*DNSRecord).key)
	}
}

func PrivateCIDRs() []string {
	return []string{
		"::/128",
		"::1/128",
		"fc00::/7",
		"fe80::/10",
		"0.0.0.0/8",
		"100.64.0.0/10",
		"10.0.0.0/8",
		"172.16.0.0/12",
		"192.168.0.0/16",
		"127.0.0.0/8",
		"169.254.0.0/16",
	}
}

func NewHostFilter(blockedCIDRs, allowedCIDRs, blockedHosts, allowedHosts []string, cacheCap int, cacheTTL time.Duration) *HostFilter {
	f := &HostFilter{
		blockedCIDRs: parseCIDRs(blockedCIDRs),
		allowedCIDRs: parseCIDRs(allowedCIDRs),
		blockedHosts: make(map[string]bool),
		allowedHosts: make(map[string]bool),
		dnsCache:     NewTTLCache(cacheCap, cacheTTL),
		lookup:       net.DefaultResolver.LookupIP,
	}
	f.AddBlockedHost(blockedHosts)
	f.AddAllowedHost(allowedHosts)
	return f
}

// SetLookupIP replaces the resolver and discards old DNS entries.
// A nil lookup restores the default resolver.
func (f *HostFilter) SetLookupIP(lookup func(context.Context, string, string) ([]net.IP, error)) {
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIP
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookup = lookup
	f.dnsCache = NewTTLCache(f.dnsCache.capacity, f.dnsCache.ttl)
}

func normalizeHost(host string) string {
	return strings.TrimRight(strings.ToLower(host), ".")
}

func (f *HostFilter) AddBlockedCIDR(cidrs []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blockedCIDRs = append(f.blockedCIDRs, parseCIDRs(cidrs)...)
}

func (f *HostFilter) AddAllowedCIDR(cidrs []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.allowedCIDRs = append(f.allowedCIDRs, parseCIDRs(cidrs)...)
}

func (f *HostFilter) AddBlockedHost(hosts []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, h := range hosts {
		f.blockedHosts[normalizeHost(h)] = true
	}
}

func (f *HostFilter) AddAllowedHost(hosts []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, h := range hosts {
		f.allowedHosts[normalizeHost(h)] = true
	}
}

func (f *HostFilter) IsBlocked(host string) (bool, error) {
	_, err := f.resolve(context.Background(), host)
	return err != nil, err
}

// checkHost and isIPBlocked require f.mu to be held for reading.
func (f *HostFilter) checkHost(host string) error {
	if f.blockedHosts[host] {
		return errors.New("host is blocked")
	}
	if len(f.allowedHosts) > 0 && !f.allowedHosts[host] {
		return errors.New("host is not in allowed list")
	}
	return nil
}

func (f *HostFilter) resolve(ctx context.Context, host string) ([]net.IP, error) {
	host = normalizeHost(host)
	f.mu.RLock()
	err := f.checkHost(host)
	lookup, cache := f.lookup, f.dnsCache
	f.mu.RUnlock()
	if err != nil {
		return nil, err
	}

	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else if cached, ok := cache.Get(host); ok {
		ips = cached.([]net.IP)
	} else {
		ips, err = lookup(ctx, "ip", host)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve host: %w", err)
		}
		if len(ips) == 0 {
			return nil, errors.New("host resolved to no addresses")
		}
		cache.Set(host, ips)
	}

	// Rules may have changed while DNS was in progress.
	f.mu.RLock()
	defer f.mu.RUnlock()
	if err := f.checkHost(host); err != nil {
		return nil, err
	}
	for _, ip := range ips {
		if ip.To16() == nil || f.isIPBlocked(ip) {
			return nil, fmt.Errorf("resolved IP %s is blocked", ip)
		}
	}
	return ips, nil
}

func (f *HostFilter) isIPBlocked(ip net.IP) bool {
	for _, cidr := range f.blockedCIDRs {
		if cidr.Contains(ip) {
			return true
		}
	}
	if len(f.allowedCIDRs) > 0 {
		for _, cidr := range f.allowedCIDRs {
			if cidr.Contains(ip) {
				return false
			}
		}
		return true
	}

	return false
}

func parseCIDRs(cidrs []string) []*net.IPNet {
	var result []*net.IPNet
	for _, cidr := range cidrs {
		_, ipNet, err := net.ParseCIDR(cidr)
		if err == nil {
			result = append(result, ipNet)
		}
	}
	return result
}

type FilteringDialer struct {
	hostFilter *HostFilter
	dial       func(context.Context, string, string) (net.Conn, error)
}

func NewFilteringDialer(filter *HostFilter) *FilteringDialer {
	return &FilteringDialer{
		hostFilter: filter,
		dial: (&net.Dialer{
			KeepAlive: 30 * time.Second,
		}).DialContext,
	}
}

func (d *FilteringDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ips, err := d.hostFilter.resolve(ctx, host)
	if err != nil {
		return nil, err
	}

	// Dial only validated literals. A second DNS lookup could return a different address.
	for _, ip := range ips {
		var conn net.Conn
		conn, err = d.dial(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, err
}
