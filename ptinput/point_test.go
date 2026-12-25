// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package ptinput

import (
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/platypus/pkg/ast"
)

func TestPt(t *testing.T) {
	pt := NewPlPt(point.Logging, "t", nil, nil, time.Now())
	if _, _, err := pt.Get("a"); err == nil {
		t.Fatal("err == nil")
	}

	if _, _, e := pt.Get("a"); e == nil {
		t.Fatal("ok")
	}

	if ok := pt.Set("a", 1, ast.Int); !ok {
		t.Fatal(ok)
	}

	if ok := pt.Set("a1", []any{1}, ast.List); !ok {
		t.Fatal(ok)
	}

	if ok := pt.Set("xx2", []any{1}, ast.List); !ok {
		t.Fatal(ok)
	}

	if ok := pt.Set("xx2", 1.2, ast.Float); !ok {
		t.Fatal(ok)
	}

	if _, _, err := pt.Get("xx2"); err != nil {
		t.Fatal(err)
	}

	if err := pt.RenameKey("xx2", "xxb"); err != nil {
		t.Fatal(err)
	}

	if ok := pt.SetTag("a", 1., ast.Float); !ok {
		t.Fatal(ok)
	}

	if ok := pt.Set("a", 1, ast.Int); !ok {
		t.Fatal(ok)
	}

	if _, ok := pt.Fields()["a"]; ok {
		t.Fatal("a in fields")
	}

	if err := pt.RenameKey("a", "b"); err != nil {
		t.Fatal(err)
	}

	if pt.PtTime().UnixNano() == 0 {
		t.Fatal("time == 0")
	}

	pt.GetAggBuckets()
	pt.SetAggBuckets(nil)

	pt.Set("time", 1, ast.Int)
	pt.KeyTime2Time()
	ppt := pt.Point()
	if ppt.Time().UnixNano() != 1 {
		t.Fatal("time != 1")
	}

	pt.MarkDrop(true)
	if !pt.Dropped() {
		t.Fatal("!dropped")
	}

	dpt := pt.Point()

	pt = WrapPoint(point.Logging, dpt)

	if _, _, err := pt.Get("b"); err != nil {
		t.Fatal(err.Error())
	}

	if _, ok := pt.Tags()["b"]; !ok {
		t.Fatal("b not in tags")
	}

	if _, dtyp, e := pt.Get("b"); e != nil || dtyp != ast.String {
		t.Fatal("not tag")
	}

	if ok := pt.Set("b", []any{}, ast.List); !ok {
		t.Fatal(ok)
	}

	if _, ok := pt.Fields()["xxb"]; !ok {
		t.Fatal("xxb not in field")
	}

	if pt.GetPtName() != "t" {
		t.Fatal("name != \"t\"")
	}

	pt.SetPtName("t2")
	if pt.GetPtName() != "t2" {
		t.Fatal("name != \"t2\"")
	}
}

func TestPlPointGetRawComposite(t *testing.T) {
	pt := NewPlPoint(point.Logging, "t", nil, map[string]any{
		"arr": []any{int64(1), "x"},
	}, time.Now())

	v, dt, err := pt.GetRaw("arr")
	if err != nil {
		t.Fatal(err)
	}

	if dt != ast.List {
		t.Fatalf("unexpected dtype: %s", dt.String())
	}

	if got, ok := v.([]any); !ok || len(got) != 2 || got[0] != int64(1) || got[1] != "x" {
		t.Fatalf("unexpected value: %#v", v)
	}
}

func TestPlPointRenameKeySelfAndCollision(t *testing.T) {
	// Self-rename must be a no-op and must not delete the key.
	pt := NewPlPoint(point.Logging, "t", map[string]string{"tk": "tv"}, map[string]any{"fk": int64(7)}, time.Now())
	if err := pt.RenameKey("fk", "fk"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if v, _, err := pt.Get("fk"); err != nil || v != int64(7) {
		t.Fatalf("self-rename corrupted field: v=%v err=%v", v, err)
	}
	if err := pt.RenameKey("tk", "tk"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if v, _, err := pt.Get("tk"); err != nil || v != "tv" {
		t.Fatalf("self-rename corrupted tag: v=%v err=%v", v, err)
	}

	// Renaming a field onto an existing tag key must remove the old tag so it does not shadow the field.
	pt2 := NewPlPoint(point.Logging, "t", map[string]string{"dst": "old_tag"}, map[string]any{"src": int64(42)}, time.Now())
	if err := pt2.RenameKey("src", "dst"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, inTags := pt2.Tags()["dst"]; inTags {
		t.Fatal("stale tag dst should have been removed")
	}
	if v, _, err := pt2.Get("dst"); err != nil || v != int64(42) {
		t.Fatalf("expected renamed field value 42, got v=%v err=%v", v, err)
	}

	// Renaming a tag onto an existing field key must remove the old field.
	pt3 := NewPlPoint(point.Logging, "t", map[string]string{"src": "new_tag"}, map[string]any{"dst": int64(99)}, time.Now())
	if err := pt3.RenameKey("src", "dst"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, inFields := pt3.Fields()["dst"]; inFields {
		t.Fatal("stale field dst should have been removed")
	}
	if v, _, err := pt3.Get("dst"); err != nil || v != "new_tag" {
		t.Fatalf("expected renamed tag value new_tag, got v=%v err=%v", v, err)
	}
}
