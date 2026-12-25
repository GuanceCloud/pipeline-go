// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

// Package iploc implement ipdb.
package iploc

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"math/bits"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/GuanceCloud/cliutils/logger"
	"github.com/GuanceCloud/pipeline-go/ptinput/ipdb"
	"github.com/GuanceCloud/pipeline-go/ptinput/utils"
	"github.com/ip2location/ip2location-go"
)

const (
	CfgIPLocFile = "iploc_file"
	CfgISPFile   = "isp_file"
)

var _ ipdb.IPdb = (*IPloc)(nil)

var l = logger.DefaultSLogger("iploc")

type DB interface {
	Get_all(ipaddress string) (ip2location.IP2Locationrecord, error)
	Close() error
}

type ip2locDB struct {
	db *ip2location.DB
}

func (d *ip2locDB) Get_all(ipaddress string) (ip2location.IP2Locationrecord, error) {
	return d.db.Get_all(ipaddress)
}

func (d *ip2locDB) Close() error {
	if d == nil || d.db == nil {
		return nil
	}
	d.db.Close()
	return nil
}

var openDB = func(f string) (DB, error) {
	db, err := ip2location.OpenDB(f)
	if err != nil {
		return nil, err
	}
	return &ip2locDB{db: db}, nil
}

const (
	FileSeparator = " "

	ErrInvalidIP = "Invalid IP address"
	ErrInvalidDB = "Invalid database file"

	geoDefaultVal = "unknown"
)

func InitLog() {
	l = logger.SLogger("iploc")
}

type IPloc struct {
	mu         sync.RWMutex
	db         DB
	ispPrefix  [33]map[uint32]string
	ispLenMask uint64
}

func NewIPLoc(dir string, config map[string]string) *IPloc {
	iploc := &IPloc{}
	iplocFile := "iploc.bin"
	ispFile := "ip2isp.txt"

	if file, ok := config[CfgIPLocFile]; ok {
		if len(file) > 0 {
			iplocFile = file
		}
	}

	if file, ok := config[CfgISPFile]; ok {
		if len(file) > 0 {
			ispFile = file
		}
	}

	if err := iploc.loadIPLib(filepath.Join(dir, iplocFile)); err != nil {
		l.Warnf("iploc load ip lib error: %s", err.Error())
	}

	if err := iploc.loadISP(filepath.Join(dir, ispFile)); err != nil {
		l.Warnf("isp file load error: %s", err.Error())
	}

	return iploc
}

// Init deprecated
func (iploc *IPloc) Init(dataDir string, config map[string]string) {
	ipdbDir := filepath.Join(dataDir, "ipdb", "iploc")
	iplocFile := "iploc.bin"
	ispFile := "ip2isp.txt"

	if file, ok := config[CfgIPLocFile]; ok {
		if len(file) > 0 {
			iplocFile = file
		}
	}

	if file, ok := config[CfgISPFile]; ok {
		if len(file) > 0 {
			ispFile = file
		}
	}

	if err := iploc.loadIPLib(filepath.Join(ipdbDir, iplocFile)); err != nil {
		l.Warnf("iploc load ip lib error: %s", err.Error())
	}

	iploc.mu.Lock()
	iploc.ispPrefix = [33]map[uint32]string{}
	iploc.ispLenMask = 0
	iploc.mu.Unlock()

	if err := iploc.loadISP(filepath.Join(ipdbDir, ispFile)); err != nil {
		l.Warnf("isp file load error: %s", err.Error())
	}
}

// Close releases the underlying ip2location database handle.
func (iploc *IPloc) Close() error {
	if iploc == nil {
		return nil
	}
	iploc.mu.Lock()
	db := iploc.db
	iploc.db = nil
	iploc.mu.Unlock()
	if db != nil {
		return db.Close()
	}
	return nil
}

func (iploc *IPloc) loadIPLib(f string) error {
	if !utils.FileExist(f) {
		l.Warnf("%v not found", f)
		return nil
	}

	db, err := openDB(f)
	if err != nil {
		return err
	}
	iploc.mu.Lock()
	oldDB := iploc.db
	iploc.db = db
	iploc.mu.Unlock()
	if oldDB != nil {
		_ = oldDB.Close()
	}

	return nil
}

func parseIPv4PrefixKey(ipCidr string) (uint32, int, bool) {
	ipPart, maskPart, hasSlash := strings.Cut(ipCidr, "/")
	prefixLen := 32
	if hasSlash {
		if strings.IndexByte(maskPart, '/') >= 0 {
			return 0, 0, false
		}
		n, err := strconv.Atoi(maskPart)
		if err != nil || n < 1 || n > 32 {
			return 0, 0, false
		}
		prefixLen = n
	}

	addr, err := netip.ParseAddr(ipPart)
	if err != nil || !addr.Is4() {
		return 0, 0, false
	}
	b := addr.As4()
	ipU32 := binary.BigEndian.Uint32(b[:])
	mask := ^uint32(0) << (32 - prefixLen)
	return ipU32 & mask, prefixLen, true
}

func (iploc *IPloc) loadISP(f string) error {
	var (
		prefixes  [33]map[uint32]string
		lenMask   uint64
		ruleCount int
	)

	if !utils.FileExist(f) {
		l.Warnf("%v not found", f)
		return nil
	}

	fd, err := os.Open(filepath.Clean(f))
	if err != nil {
		return err
	}

	defer fd.Close() //nolint:errcheck,gosec

	scanner := bufio.NewScanner(fd)
	for scanner.Scan() {
		contents := strings.Split(scanner.Text(), FileSeparator)
		if len(contents) != 2 {
			continue
		}

		maskedIP, prefixLen, ok := parseIPv4PrefixKey(contents[0])
		if !ok {
			continue
		}
		m := prefixes[prefixLen]
		if m == nil {
			m = make(map[uint32]string)
			prefixes[prefixLen] = m
		}
		if _, exists := m[maskedIP]; !exists {
			ruleCount++
		}
		m[maskedIP] = contents[1]
		lenMask |= uint64(1) << prefixLen
	}

	if ruleCount != 0 {
		iploc.mu.Lock()
		iploc.ispPrefix = prefixes
		iploc.ispLenMask = lenMask
		iploc.mu.Unlock()
		l.Infof("found new %d rules", ruleCount)
	} else {
		l.Infof("no rules founded")
	}

	return nil
}

func (iploc *IPloc) SearchIsp(ip string) string {
	iploc.mu.RLock()
	defer iploc.mu.RUnlock()
	return iploc.searchIspLocked(ip)
}

func (iploc *IPloc) searchIspLocked(ip string) string {
	if iploc.ispLenMask == 0 {
		return "unknown"
	}

	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.Is4() {
		return "unknown"
	}
	b := addr.As4()
	ipU32 := binary.BigEndian.Uint32(b[:])

	remaining := iploc.ispLenMask
	for remaining != 0 {
		prefixLen := bits.Len64(remaining) - 1
		remaining &^= uint64(1) << prefixLen
		mask := ^uint32(0) << (32 - prefixLen)
		if v, ok := iploc.ispPrefix[prefixLen][ipU32&mask]; ok {
			return v
		}
	}
	return "unknown"
}

func (iploc *IPloc) Geo(ip string) (*ipdb.IPdbRecord, error) {
	return iploc.GeoWithChecker(ip, nil)
}

func (iploc *IPloc) GeoWithChecker(ip string, check ipdb.CheckData) (*ipdb.IPdbRecord, error) {
	record := &ipdb.IPdbRecord{}
	iploc.mu.RLock()
	if iploc.db == nil {
		iploc.mu.RUnlock()
		return record, nil
	}

	r, err := iploc.db.Get_all(ip)
	if err != nil {
		iploc.mu.RUnlock()
		return nil, err
	}
	isp := iploc.searchIspLocked(ip)
	iploc.mu.RUnlock()

	switch r.City {
	case ErrInvalidIP, ErrInvalidDB:
		r.City = geoDefaultVal
	}

	switch r.Region {
	case ErrInvalidIP, ErrInvalidDB:
		r.Region = geoDefaultVal
	}

	switch r.Country_short {
	case ErrInvalidIP, ErrInvalidDB:
		r.Country_short = geoDefaultVal
	}

	record.City = r.City
	record.Region = r.Region
	record.Country = r.Country_short
	record.Isp = isp

	if check != nil {
		return check(record), err
	} else {
		return record.CheckData(), err
	}
}

func (iploc *IPloc) get(ip string) (*ip2location.IP2Locationrecord, error) {
	iploc.mu.RLock()
	defer iploc.mu.RUnlock()
	if iploc.db == nil {
		return nil, fmt.Errorf("GEO DB not set")
	}

	r, err := iploc.db.Get_all(ip)
	if err != nil {
		return nil, err
	}

	return &r, nil
}
