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

// ip2locGlobalMu synchronizes ip2location.OpenDB (which mutates package-level
// IPv6 big.Int bounds in ip2location-go v8.3.0) against concurrent Get_all reads.
var ip2locGlobalMu sync.RWMutex

func (d *ip2locDB) Get_all(ipaddress string) (ip2location.IP2Locationrecord, error) {
	ip2locGlobalMu.RLock()
	defer ip2locGlobalMu.RUnlock()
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
	ip2locGlobalMu.Lock()
	db, err := ip2location.OpenDB(f)
	ip2locGlobalMu.Unlock()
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
	reloadMu   sync.Mutex
	mu         sync.RWMutex
	db         DB
	ispPrefix  [33]map[uint32]string
	ispLenMask uint64
}

func NewIPLoc(dir string, config map[string]string) *IPloc {
	iploc := &IPloc{}
	iploc.reload(dir, config)
	return iploc
}

// Init deprecated
func (iploc *IPloc) Init(dataDir string, config map[string]string) {
	iploc.reload(filepath.Join(dataDir, "ipdb", "iploc"), config)
}

func (iploc *IPloc) reload(dir string, config map[string]string) {
	iploc.reloadMu.Lock()
	defer iploc.reloadMu.Unlock()

	iplocFile := "iploc.bin"
	ispFile := "ip2isp.txt"

	if file, ok := config[CfgIPLocFile]; ok && len(file) > 0 {
		iplocFile = file
	}
	if file, ok := config[CfgISPFile]; ok && len(file) > 0 {
		ispFile = file
	}

	var (
		newDB    DB
		dbLoaded bool
	)
	dbPath := filepath.Join(dir, iplocFile)
	if !utils.FileExist(dbPath) {
		l.Warnf("%v not found", dbPath)
	} else {
		db, err := openDB(dbPath)
		if err != nil {
			l.Warnf("iploc load ip lib error: %s", err.Error())
		} else {
			newDB = db
			dbLoaded = true
		}
	}

	prefixes, lenMask, ruleCount, ispFound, ispErr := parseISPFile(filepath.Join(dir, ispFile))
	if ispErr != nil {
		l.Warnf("isp file load error: %s", ispErr.Error())
	} else if ispFound {
		if ruleCount != 0 {
			l.Infof("found new %d rules", ruleCount)
		} else {
			l.Infof("no rules founded")
		}
	}

	var oldDB DB
	iploc.mu.Lock()
	if dbLoaded {
		oldDB = iploc.db
		iploc.db = newDB
	}
	// Publish DB and ISP state atomically together; if DB load failed while an
	// existing DB stays active, only replace ISP rules when a valid ISP file loaded.
	if dbLoaded || (ispErr == nil && ispFound) {
		if ispErr == nil && ruleCount != 0 {
			iploc.ispPrefix = prefixes
			iploc.ispLenMask = lenMask
		} else if dbLoaded {
			iploc.ispPrefix = [33]map[uint32]string{}
			iploc.ispLenMask = 0
		}
	}
	iploc.mu.Unlock()

	if oldDB != nil {
		_ = oldDB.Close()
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

func parseISPFile(f string) ([33]map[uint32]string, uint64, int, bool, error) {
	var (
		prefixes  [33]map[uint32]string
		lenMask   uint64
		ruleCount int
	)

	if !utils.FileExist(f) {
		l.Warnf("%v not found", f)
		return prefixes, 0, 0, false, nil
	}

	fd, err := os.Open(filepath.Clean(f))
	if err != nil {
		return prefixes, 0, 0, false, err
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
	if err := scanner.Err(); err != nil {
		return prefixes, 0, 0, false, err
	}
	return prefixes, lenMask, ruleCount, true, nil
}

func (iploc *IPloc) loadISP(f string) error {
	prefixes, lenMask, ruleCount, found, err := parseISPFile(f)
	if err != nil || !found {
		return err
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

func (iploc *IPloc) lookupGeoAndISP(ip string) (ip2location.IP2Locationrecord, string, bool, error) {
	iploc.mu.RLock()
	defer iploc.mu.RUnlock()
	if iploc.db == nil {
		return ip2location.IP2Locationrecord{}, "", false, nil
	}
	r, err := iploc.db.Get_all(ip)
	if err != nil {
		return ip2location.IP2Locationrecord{}, "", true, err
	}
	return r, iploc.searchIspLocked(ip), true, nil
}

func (iploc *IPloc) GeoWithChecker(ip string, check ipdb.CheckData) (*ipdb.IPdbRecord, error) {
	record := &ipdb.IPdbRecord{}
	r, isp, hasDB, err := iploc.lookupGeoAndISP(ip)
	if !hasDB {
		return record, nil
	}
	if err != nil {
		return nil, err
	}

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
