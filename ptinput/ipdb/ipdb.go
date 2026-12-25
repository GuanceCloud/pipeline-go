// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

// Package ipdb define the interface for ip location or isp.
package ipdb

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

type CheckData func(*IPdbRecord) *IPdbRecord

type IPdb interface {
	Init(dataDir string, config map[string]string) //deprecated
	Geo(ip string) (*IPdbRecord, error)
	GeoWithChecker(ip string, check CheckData) (*IPdbRecord, error)
	SearchIsp(ip string) string
}

type IPdbRecord struct {
	Country   string
	Region    string
	City      string
	Isp       string
	Latitude  float32
	Longitude float32
	Timezone  string
	Areacode  string
}

func (record *IPdbRecord) CheckData() *IPdbRecord {
	switch record.Country { // #issue 354
	case "TW":
		record.Country = "CN"
		record.Region = "Taiwan"
	case "MO":
		record.Country = "CN"
		record.Region = "Macao"
	case "HK":
		record.Country = "CN"
		record.Region = "Hong Kong"
	}
	return record
}

func ParseIPCIDR(ipCidr string) (string, error) {
	ipPart, maskPart, hasSlash := strings.Cut(ipCidr, "/")
	cidrLen := 32
	if hasSlash {
		if strings.IndexByte(maskPart, '/') >= 0 {
			return "", fmt.Errorf("invalid cidr mask: %s", maskPart)
		}
		n, err := strconv.Atoi(maskPart)
		if err != nil {
			return "", err
		}
		if n < 0 || n > 32 {
			return "", fmt.Errorf("invalid cidr mask length: %d", n)
		}
		cidrLen = n
	}

	addr, err := netip.ParseAddr(ipPart)
	if err != nil || !addr.Is4() {
		return "", fmt.Errorf("invalid ip address")
	}

	b := addr.As4()
	var buf [32]byte
	pos := 0
	rem := cidrLen
	for i := 0; i < 4 && rem > 0; i++ {
		bitsStr := BitConvTemplate[b[i]]
		if rem >= 8 {
			copy(buf[pos:pos+8], bitsStr)
			pos += 8
			rem -= 8
		} else {
			copy(buf[pos:pos+rem], bitsStr[:rem])
			pos += rem
			rem = 0
		}
	}
	return string(buf[:cidrLen]), nil
}
