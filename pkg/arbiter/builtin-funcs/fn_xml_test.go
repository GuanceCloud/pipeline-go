// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"testing"
)

func TestXML(t *testing.T) {
	cases := append([]ProgCase{}, cXMLTest.Progs...)
	for _, tc := range cases {
		runCase(t, tc)
	}
}

func TestXMLMissingXPath(t *testing.T) {
	runCase(t, ProgCase{
		Name: "missing_xpath",
		Script: `v, ok = xml_query("<root/>", "/root/missing")
printf("[%s] %v",v,ok)`,
		Stdout: "[] false",
	})
}
