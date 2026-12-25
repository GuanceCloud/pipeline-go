package ptinput

import (
	"strconv"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/stretchr/testify/assert"
)

type tcase struct {
	name    string
	tags    map[string]string
	fiellds map[string]any
	time    time.Time

	cat point.Category
}

func (c *tcase) Point() *point.Point {
	kvs := point.NewKVs(c.fiellds)
	for k, v := range c.tags {
		kvs = kvs.SetTag(k, v)
	}

	var opt []point.Option

	switch c.cat {
	case point.Metric:
		opt = point.DefaultMetricOptions()
	case point.Object:
		opt = point.DefaultObjectOptions()
	default:
		opt = point.DefaultLoggingOptions()
	}
	opt = append(opt, point.WithTime(c.time))
	return point.NewPoint(c.name, kvs, opt...)
}

func TestPlPt(t *testing.T) {
	cases := []tcase{
		{
			name: "t1",
			tags: map[string]string{
				"t1": "v1",
				"t2": "v2",
			},
			fiellds: map[string]any{
				"f1": 1,
				"f2": 2,
			},
			cat:  point.Metric,
			time: time.Now(),
		},
	}

	pt := cases[0].Point()

	plpt := PtWrap(cases[0].cat, pt)

	plpt.Set("f1", "f1", ast.String)
	plpt.Set("f3", "v3", ast.String)
	plpt.Set("t2", "v3", ast.String)
}

func TestPlPt2(t *testing.T) {
	pt := point.NewPoint("t", point.NewKVs(map[string]any{
		"a1":  "1",
		"xx2": "1",
	}), point.WithTime(time.Now()))

	pp := PtWrap(point.Logging, pt)
	if _, _, err := pp.Get("a"); err == nil {
		t.Fatal("err == nil")
	}

	if _, _, e := pp.Get("a"); e == nil {
		t.Fatal("ok")
	}

	if ok := pp.Set("a", 1, ast.Int); !ok {
		t.Fatal(ok)
	}

	if ok := pp.Set("a1", []any{1}, ast.List); !ok {
		t.Fatal(ok)
	}

	if ok := pp.Set("xx2", []any{1}, ast.List); !ok {
		t.Fatal(ok)
	}

	if ok := pp.Set("xx2", 1.2, ast.Float); !ok {
		t.Fatal(ok)
	}

	if v, _, err := pp.Get("xx2"); err != nil {
		assert.Equal(t, 1.2, v)
		t.Fatal(err)
	}

	if err := pp.RenameKey("xx2", "xxb"); err != nil {
		t.Fatal(err)
	}

	if ok := pp.SetTag("a", 1., ast.Float); !ok {
		t.Fatal(ok)
	}

	if ok := pp.Set("a", 1, ast.Int); !ok {
		t.Fatal(ok)
	}

	if _, ok := pp.Fields()["a"]; ok {
		t.Fatal("a in fields")
	}

	if err := pp.RenameKey("a", "b"); err != nil {
		t.Fatal(err)
	}

	if pp.PtTime().UnixNano() == 0 {
		t.Fatal("time == 0")
	}

	pp.GetAggBuckets()
	pp.SetAggBuckets(nil)

	pp.Set("time", 1, ast.Int)
	pp.KeyTime2Time()
	ppt := pp.Point()
	if ppt.Time().UnixNano() != 1 {
		t.Fatal("time != 1")
	}

	pp.MarkDrop(true)
	if !pp.Dropped() {
		t.Fatal("!dropped")
	}

	dpt := pp.Point()

	pp = PtWrap(point.Logging, dpt)

	if _, _, err := pp.Get("b"); err != nil {
		t.Fatal(err.Error())
	}

	if _, ok := pp.Tags()["b"]; !ok {
		t.Fatal("b not in tags")
	}

	if _, dtyp, e := pp.Get("b"); e != nil || dtyp != ast.String {
		t.Fatal("not tag")
	}

	if ok := pp.Set("b", []any{}, ast.List); !ok {
		t.Fatal(ok)
	}

	if _, ok := pp.Fields()["xxb"]; !ok {
		t.Fatal("xxb not in field")
	}

	if pp.GetPtName() != "t" {
		t.Fatal("name != \"t\"")
	}

	pp.SetPtName("t2")
	if pp.GetPtName() != "t2" {
		t.Fatal("name != \"t2\"")
	}
}

func TestPtGetRawComposite(t *testing.T) {
	raw := point.NewPoint("t",
		point.KVs{
			point.NewKV("arr", []int{1, 2}),
		},
		point.DefaultLoggingOptions()...)
	pt := PtWrap(point.Logging, raw)

	v, dt, err := pt.GetRaw("arr")
	assert.NoError(t, err)
	assert.Equal(t, ast.List, dt)
	assert.Equal(t, []any{int64(1), int64(2)}, v)

	v, dt, err = pt.Get("arr")
	assert.NoError(t, err)
	assert.Equal(t, ast.String, dt)
	assert.Equal(t, `[1,2]`, v)
}

func TestPtSetPreserveComposite(t *testing.T) {
	pt := NewPlPt(point.Logging, "t", nil, nil, time.Now())

	ok := pt.Set("arr", []any{int64(1), int64(2)}, ast.List)
	assert.True(t, ok)

	v, dt, err := pt.GetRaw("arr")
	assert.NoError(t, err)
	assert.Equal(t, ast.List, dt)
	assert.Equal(t, []any{int64(1), int64(2)}, v)

	raw := pt.Point().KVs().Get("arr")
	assert.NotNil(t, raw)
	assert.Equal(t, []int64{1, 2}, raw.Raw())
}

func TestPtSetPreserveMap(t *testing.T) {
	pt := NewPlPt(point.Logging, "t", nil, nil, time.Now())

	ok := pt.Set("obj", map[string]any{"a": int64(1), "b": "x"}, ast.Map)
	assert.True(t, ok)

	v, dt, err := pt.GetRaw("obj")
	assert.NoError(t, err)
	assert.Equal(t, ast.Map, dt)
	assert.Equal(t, map[string]any{"a": int64(1), "b": "x"}, v)

	v, dt, err = pt.Get("obj")
	assert.NoError(t, err)
	assert.Equal(t, ast.String, dt)
	assert.Equal(t, `{"a":1,"b":"x"}`, v)
}

func TestPtSetReplacesExistingField(t *testing.T) {
	pt := NewPlPt(point.Logging, "t", nil, nil, time.Now())

	assert.True(t, pt.Set("dup", "old", ast.String))
	assert.True(t, pt.Set("dup", "new", ast.String))

	kv, count := findPointKV(pt.Point(), "dup")
	assert.Equal(t, 1, count)
	assert.NotNil(t, kv)
	assert.False(t, kv.IsTag)
	assert.Equal(t, "new", pt.Fields()["dup"])
}

func TestPtSetPreservesExistingTag(t *testing.T) {
	pt := NewPlPt(point.Logging, "t", nil, nil, time.Now())

	assert.True(t, pt.SetTag("status", "old", ast.String))
	assert.True(t, pt.Set("status", "new", ast.String))

	kv, count := findPointKV(pt.Point(), "status")
	assert.Equal(t, 1, count)
	assert.NotNil(t, kv)
	assert.True(t, kv.IsTag)
	assert.Equal(t, "new", pt.Tags()["status"])
	_, existsAsField := pt.Fields()["status"]
	assert.False(t, existsAsField)
}

func TestPtSetTagReplacesExistingField(t *testing.T) {
	pt := NewPlPt(point.Logging, "t", nil, nil, time.Now())

	assert.True(t, pt.Set("status", "old", ast.String))
	assert.True(t, pt.SetTag("status", "new", ast.String))

	kv, count := findPointKV(pt.Point(), "status")
	assert.Equal(t, 1, count)
	assert.NotNil(t, kv)
	assert.True(t, kv.IsTag)
	assert.Equal(t, "new", pt.Tags()["status"])
	_, existsAsField := pt.Fields()["status"]
	assert.False(t, existsAsField)
}

func findPointKV(pt *point.Point, key string) (*point.Field, int) {
	var found *point.Field
	count := 0
	for _, kv := range pt.KVs() {
		if kv.Key == key {
			found = kv
			count++
		}
	}
	return found, count
}

var lp = []byte(`gin app="deployment-forethought-kodo-kodo",client_ip="172.1***03",cluster_name_k8s="k8s-daily",container_id="dcbacc667c1534127d4f4c531fc26f613f4e6f822e646dee4e4bdbc5e87920c4",container_name="kodo",deployment="kodo",filepath="/rootfs/var/log/pods/forethought-kodo_kodo-7dc8b5c448-rmcpb_bd5159c7-df57-4346-987d-fc6883aeabea/kodo/0.log",test_site="daily",host="cluster_a_cn-hangzhou.172.1***.102",host_ip="172.1***.102",image="registry.****.com/ko**:testing-202*****",log_read_lines=289892,message="[GIN] 2024/11/15 - 10:56:07 | 403 | 759.859µs |  172.16.200.203 | POST    \"/v1/write/metric?token=****************842cda605c6cb87e3a7b8\"",message_length=137,namespace="forethought-kodo",pod-template-hash="7dc8b5c448",pod_ip="10.113.0.204",pod_name="kodo-7dc8b5c448-rmcpb",real_host="hz--daily-002",region="cn-hangzhou",service="kodo",status="warning",time_ns=1731639367526632400,time_us=1731639367526632,timestamp="2024/11/15 - 10:56:07",zone_id="cn-hangzhou-j" 1731639367526000000`)

func BenchmarkPts(b *testing.B) {
	dec := point.GetDecoder()
	pts, err := dec.Decode([]byte(lp))
	assert.NoError(b, err)
	pt := pts[0]
	pt.KVs().Set("message", "")

	b.Run("pt_old_add", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			pts, _ := dec.Decode(lp)
			pt := pts[0]
			pti := WrapPoint(point.Logging, pt)
			ptMockOperatorAdd(pti)
			pti.Point()
		}
	})

	b.Run("pt_add", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			pts, _ := dec.Decode(lp)
			pt := pts[0]
			pti := PtWrap(point.Logging, pt)
			ptMockOperatorAdd(pti)
			pti.Point()
		}
	})

	b.Run("pt_old_drop", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			pts, _ := dec.Decode(lp)
			pt := pts[0]
			pti := WrapPoint(point.Logging, pt)
			ptMockOperatorDrop(pti)
			pti.Point()
		}
	})

	b.Run("pt_drop", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			pts, _ := dec.Decode(lp)
			pt := pts[0]
			pti := PtWrap(point.Logging, pt)
			ptMockOperatorDrop(pti)
			pti.Point()
		}
	})

	b.Run("pt_old_del", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			pts, _ := dec.Decode(lp)
			pt := pts[0]
			pti := WrapPoint(point.Logging, pt)
			ptMockOperatorDel(pti)
			pti.Point()
		}
	})

	b.Run("pt_del", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			pts, _ := dec.Decode(lp)
			pt := pts[0]
			pti := PtWrap(point.Logging, pt)
			ptMockOperatorDel(pti)
			pti.Point()
		}
	})
}

func ptMockOperatorAdd(pti PlInputPt) {
	for i := 0; i < 5; i++ {
		_, _, _ = pti.Get("_")
	}

	n := "xyz_"
	for i := 0; i < 20; i++ {
		n := n + strconv.Itoa(i)
		pti.Set(n, n, ast.String)
	}
}

func ptMockOperatorDrop(pti PlInputPt) {
	for i := 0; i < 5; i++ {
		_, _, _ = pti.Get("_")
	}

	pti.MarkDrop(true)
}

func ptMockOperatorDel(pti PlInputPt) {
	for i := 0; i < 5; i++ {
		_, _, _ = pti.Get("_")
	}

	n := "xyz_"
	for i := 0; i < 10; i++ {
		n += strconv.Itoa(i)
		pti.Set(n, n, ast.String)
	}

	for i := 0; i < 5; i++ {
		n += strconv.Itoa(15 - i - 1)
		pti.Set(n, n, ast.String)
	}
}

var (
	benchTagsSink   map[string]string
	benchFieldsSink map[string]any
)

func BenchmarkPtTagsFields(b *testing.B) {
	pt := newBenchmarkPt(12, 80)

	b.Run("tags", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			benchTagsSink = pt.Tags()
		}
	})

	b.Run("fields", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			benchFieldsSink = pt.Fields()
		}
	})

	b.Run("tags_fields", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			benchTagsSink = pt.Tags()
			benchFieldsSink = pt.Fields()
		}
	})
}

func newBenchmarkPt(tagCount, fieldCount int) *Pt {
	tags := make(map[string]string, tagCount)
	fields := make(map[string]any, fieldCount+1)
	fields[Originkey] = "bench message"
	for i := 0; i < tagCount; i++ {
		tags["tag_"+strconv.Itoa(i)] = "value_" + strconv.Itoa(i)
	}
	for i := 0; i < fieldCount; i++ {
		fields["field_"+strconv.Itoa(i)] = int64(i)
	}
	return NewPlPt(point.Logging, "bench", tags, fields, time.Now()).(*Pt)
}

func TestPtSetInPlaceScalarOverwrite(t *testing.T) {
	pt := NewPlPt(point.Logging, "t",
		map[string]string{"env": "prod"},
		map[string]any{
			"s": "v1",
			"i": int64(1),
			"f": float64(1.5),
			"b": true,
		},
		time.Now(),
	).(*Pt)

	origTag := pt.Point().KVs().Get("env")
	origS := pt.Point().KVs().Get("s")
	origI := pt.Point().KVs().Get("i")
	origF := pt.Point().KVs().Get("f")
	origB := pt.Point().KVs().Get("b")

	pt.SetTag("env", "staging", ast.String)
	pt.Set("s", "v2", ast.String)
	pt.Set("i", int64(42), ast.Int)
	pt.Set("f", float64(3.25), ast.Float)
	pt.Set("b", false, ast.Bool)

	assert.Same(t, origTag, pt.Point().KVs().Get("env"))
	assert.Same(t, origS, pt.Point().KVs().Get("s"))
	assert.Same(t, origI, pt.Point().KVs().Get("i"))
	assert.Same(t, origF, pt.Point().KVs().Get("f"))
	assert.Same(t, origB, pt.Point().KVs().Get("b"))

	assert.Equal(t, "staging", pt.Tags()["env"])
	assert.Equal(t, "v2", pt.Fields()["s"])
	assert.Equal(t, int64(42), pt.Fields()["i"])
	assert.Equal(t, float64(3.25), pt.Fields()["f"])
	assert.Equal(t, false, pt.Fields()["b"])

	// Type change replaces field cleanly.
	pt.Set("s", int64(99), ast.Int)
	assert.Equal(t, int64(99), pt.Fields()["s"])

	// Tag promotion replaces field cleanly.
	pt.SetTag("s", "promoted", ast.String)
	assert.Equal(t, "promoted", pt.Tags()["s"])
	_, inFields := pt.Fields()["s"]
	assert.False(t, inFields)

	// NewPlPt: tag overrides duplicate field key.
	pt2 := NewPlPt(point.Logging, "t2",
		map[string]string{"dup": "tagval"},
		map[string]any{"dup": "fieldval", "other": int64(7)},
		time.Now(),
	)
	assert.Equal(t, "tagval", pt2.Tags()["dup"])
	_, dupInFields := pt2.Fields()["dup"]
	assert.False(t, dupInFields)
	assert.Equal(t, int64(7), pt2.Fields()["other"])
}

func TestConv2StringFastPath(t *testing.T) {
	cases := []struct {
		v     any
		dtype ast.DType
		want  string
	}{
		{"hello", ast.String, "hello"},
		{int64(-1234567890), ast.Int, "-1234567890"},
		{float64(3.14159), ast.Float, "3.14159"},
		{true, ast.Bool, "true"},
		{false, ast.Bool, "false"},
		{nil, ast.Nil, ""},
		{[]any{int64(1), "a"}, ast.List, `[1,"a"]`},
		{map[string]any{"k": "v"}, ast.Map, `{"k":"v"}`},
	}
	for _, tc := range cases {
		got, err := Conv2String(tc.v, tc.dtype)
		assert.NoError(t, err)
		assert.Equal(t, tc.want, got)
	}
}

func BenchmarkPtSetOverwrite(b *testing.B) {
	pt := newBenchmarkPt(4, 16)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		pt.Set(Originkey, "updated message", ast.String)
		pt.Set("field_0", int64(i), ast.Int)
		pt.SetTag("tag_0", "updated_tag", ast.String)
	}
}
