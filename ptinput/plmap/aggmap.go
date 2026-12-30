// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package plmap

import (
	"fmt"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/GuanceCloud/cliutils/logger"
	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/ptinput/utils"
	"github.com/spf13/cast"
)

// hashStringTuple computes an allocation-free length-delimited FNV-1a 64-bit
// hash so tuples like ["ab", "c"] and ["a", "bc"] never share a hash encoding.
func hashStringTuple(elems []string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for _, s := range elems {
		n := uint64(len(s))
		for shift := 0; shift < 64; shift += 8 {
			h ^= (n >> shift) & 0xff
			h *= prime64
		}
		for i := 0; i < len(s); i++ {
			h ^= uint64(s[i])
			h *= prime64
		}
		h ^= 0xff
		h *= prime64
	}
	return h
}

var l = logger.DefaultSLogger("pl-map")

func InitLog() {
	l = logger.SLogger("pl-map")
}

const (
	DefaultMaxBuckets     = 256
	DefaultMaxTagGroups   = 64
	DefaultMaxCardinality = 100_000
	MinAggInterval        = 100 * time.Millisecond
)

type AggBuckets struct {
	uploadDataFn UploadFunc
	// key: [hash(name), hash(...tagName)]
	data map[point.Category]map[string]*bucket

	gTags [][2]string

	maxBuckets     int
	maxTagGroups   int
	maxCardinality int
	closed         bool

	sync.RWMutex
}

func NewAggBkt(upFn UploadFunc, globalTags [][2]string) *AggBuckets {
	return &AggBuckets{
		uploadDataFn:   upFn,
		data:           map[point.Category]map[string]*bucket{},
		gTags:          append([][2]string(nil), globalTags...),
		maxBuckets:     DefaultMaxBuckets,
		maxTagGroups:   DefaultMaxTagGroups,
		maxCardinality: DefaultMaxCardinality,
	}
}

// SetLimits configures maximum concurrent buckets and per-bucket tag-value
// series cardinality (<= 0 resets each bound to its default).
func (a *AggBuckets) SetLimits(maxBuckets, maxCardinality int) {
	a.Lock()
	defer a.Unlock()
	if maxBuckets <= 0 {
		maxBuckets = DefaultMaxBuckets
	}
	if maxCardinality <= 0 {
		maxCardinality = DefaultMaxCardinality
	}
	a.maxBuckets = maxBuckets
	a.maxCardinality = maxCardinality
}

func (a *AggBuckets) totalBucketsLocked() int {
	n := 0
	for _, catBuk := range a.data {
		n += len(catBuk)
	}
	return n
}

func (a *AggBuckets) CreateBucket(cat point.Category, name string, interval time.Duration,
	count int, keepValue bool, constTags map[string]string,
) {
	a.RLock()
	if a.closed {
		a.RUnlock()
		return
	}
	var buk *bucket
	if catBuk, ok := a.data[cat]; ok {
		buk = catBuk[name]
	}
	a.RUnlock()
	if buk != nil {
		buk.setExtraTag(constTags)
		return
	}

	if interval > 0 && interval < MinAggInterval {
		interval = MinAggInterval
	}

	a.Lock()
	if a.closed {
		a.Unlock()
		return
	}
	if a.data == nil {
		a.data = map[point.Category]map[string]*bucket{}
	}

	catBuk, ok := a.data[cat]
	if !ok {
		catBuk = map[string]*bucket{}
		a.data[cat] = catBuk
	}

	var created bool
	buk, ok = catBuk[name]
	if !ok {
		maxBkt := a.maxBuckets
		if maxBkt <= 0 {
			maxBkt = DefaultMaxBuckets
		}
		if a.totalBucketsLocked() >= maxBkt {
			a.Unlock()
			return
		}
		maxTG := a.maxTagGroups
		if maxTG <= 0 {
			maxTG = DefaultMaxTagGroups
		}
		maxCard := a.maxCardinality
		if maxCard <= 0 {
			maxCard = DefaultMaxCardinality
		}
		buk = newBucket(cat, name, interval, count,
			keepValue, a.uploadDataFn, a.gTags, maxTG, maxCard)
		buk.setExtraTag(constTags)
		catBuk[name] = buk

		buk.startScan()
		created = true
	}
	a.Unlock()

	if !created {
		buk.setExtraTag(constTags)
	}
}

func (a *AggBuckets) SetUploadFunc(fn UploadFunc) {
	a.Lock()
	defer a.Unlock()
	a.uploadDataFn = fn
}

func (a *AggBuckets) stopAllBuckets(markClosed bool) {
	a.Lock()
	if markClosed {
		a.closed = true
	}
	var buckets []*bucket
	for _, catBuk := range a.data {
		for name, b := range catBuk {
			buckets = append(buckets, b)
			delete(catBuk, name)
		}
	}
	a.Unlock()

	for _, b := range buckets {
		b.stopScan()
	}
}

func (a *AggBuckets) StopAllBukScanner() {
	a.stopAllBuckets(false)
}

// Close permanently retires this AggBuckets instance, stopping all active
// bucket scanners and rejecting any subsequent CreateBucket calls.
func (a *AggBuckets) Close() {
	a.stopAllBuckets(true)
}

func (a *AggBuckets) GetBucket(cat point.Category, name string) (*bucket, bool) {
	a.RLock()
	defer a.RUnlock()

	if a.data == nil {
		return nil, false
	}
	if buks, ok := a.data[cat]; !ok {
		return nil, false
	} else {
		v, ok := buks[name]
		return v, ok
	}
}

type aggFields struct {
	tags   []string
	fields map[string]aggMetric
}

type ptsGroup struct {
	timeline map[uint64][]*aggFields

	countLimit int
}

func (g *ptsGroup) addMetric(tagsValue []string, name, action string, value any, seriesCount *int, maxSeries int) bool {
	if !isValidAggAction(action) {
		return false
	}
	if g.timeline == nil {
		g.timeline = map[uint64][]*aggFields{}
	}

	tagsHash := hashStringTuple(tagsValue)

	var agg *aggFields
	for _, cand := range g.timeline[tagsHash] {
		if slices.Equal(cand.tags, tagsValue) {
			agg = cand
			break
		}
	}
	if agg == nil {
		if maxSeries > 0 && seriesCount != nil && *seriesCount >= maxSeries {
			return false
		}
		clonedTags := make([]string, len(tagsValue))
		copy(clonedTags, tagsValue)
		agg = &aggFields{
			tags:   clonedTags,
			fields: map[string]aggMetric{},
		}
		g.timeline[tagsHash] = append(g.timeline[tagsHash], agg)
		if seriesCount != nil {
			*seriesCount++
		}
	}

	m, ok := agg.fields[name]
	if !ok {
		m, ok = NewAggMetric(name, action)
		if !ok {
			return false
		}
		agg.fields[name] = m
	}
	m.Append(value)

	return true
}

type tagNameGroup struct {
	tagsName []string
	group    *ptsGroup
}

type bucket struct {
	bukName string

	category point.Category

	interval   time.Duration
	keepValue  bool
	countLimit int
	curCount   int

	// tagsNameHash -> collision-safe entries (tagsName + ptsGroup)
	groups       map[uint64][]*tagNameGroup
	groupCount   int
	seriesCount  int
	maxTagGroups int
	maxSeries    int

	extraTags  map[string]string
	globalTags [][2]string

	stop    chan struct{}
	stopped bool

	uploadFn UploadFunc

	sync.Mutex
}

func (buk *bucket) startScan() {
	if buk.stop != nil || buk.interval <= 0 {
		return
	}

	stop := make(chan struct{})
	buk.stop = stop

	go func() {
		ticker := time.NewTicker(buk.interval)
		defer ticker.Stop()

		defer func() {
			if r := recover(); r != nil {
				buf := make([]byte, 4096) //nolint:gomnd
				buf = buf[:runtime.Stack(buf, false)]

				if e, ok := r.(error); ok {
					buf = append([]byte(fmt.Sprintf("%s\n", e.Error())), buf...)
				}
				l.Errorf("%s", buf)
			}
		}()

		for {
			select {
			case <-ticker.C:
				buk.Lock()
				pts := endAgg(buk)
				uploadFn := buk.uploadFn
				cat := buk.category
				bukName := buk.bukName
				buk.Unlock()
				if len(pts) > 0 && uploadFn != nil {
					_ = uploadFn(cat, bukName, pts)
				}
			case <-stop:
				return
			}
		}
	}()
}

func (buk *bucket) stopScan() {
	buk.Lock()
	if buk.stopped {
		buk.Unlock()
		return
	}
	buk.stopped = true
	if buk.stop != nil {
		close(buk.stop)
		buk.stop = nil
	}

	var pts []*point.Point
	uploadFn := buk.uploadFn
	cat := buk.category
	bukName := buk.bukName
	if uploadFn != nil {
		pts = endAgg(buk)
	}
	buk.curCount = 0
	buk.Unlock()

	if len(pts) > 0 && uploadFn != nil {
		_ = uploadFn(cat, bukName, pts)
	}
}

func (buk *bucket) setExtraTag(extra map[string]string) {
	var cloned map[string]string
	if len(extra) > 0 {
		cloned = make(map[string]string, len(extra))
		for k, v := range extra {
			cloned[k] = v
		}
	}

	buk.Lock()
	defer buk.Unlock()

	buk.extraTags = cloned
}

func (buk *bucket) AddMetric(fieldName, action string, tagsName,
	tagsValue []string, aggField any,
) bool {
	if len(tagsName) != len(tagsValue) || !isValidAggAction(action) {
		return false
	}
	tagNameHash := hashStringTuple(tagsName)

	var (
		pts      []*point.Point
		uploadFn UploadFunc
		cat      point.Category
		bukName  string
	)

	buk.Lock()

	if buk.groups == nil {
		buk.groups = map[uint64][]*tagNameGroup{}
	}

	var group *ptsGroup
	for _, entry := range buk.groups[tagNameHash] {
		if slices.Equal(entry.tagsName, tagsName) {
			group = entry.group
			break
		}
	}
	if group == nil {
		if buk.maxTagGroups > 0 && buk.groupCount >= buk.maxTagGroups {
			buk.Unlock()
			return false
		}
		t := make([]string, len(tagsName))
		copy(t, tagsName)
		group = &ptsGroup{
			countLimit: buk.countLimit,
		}
		buk.groups[tagNameHash] = append(buk.groups[tagNameHash], &tagNameGroup{
			tagsName: t,
			group:    group,
		})
		buk.groupCount++
	}

	added := group.addMetric(tagsValue, fieldName, action, aggField, &buk.seriesCount, buk.maxSeries)
	if added && buk.countLimit > 0 {
		buk.curCount++
		if buk.curCount >= buk.countLimit {
			if buk.uploadFn != nil {
				pts = endAgg(buk)
				uploadFn = buk.uploadFn
				cat = buk.category
				bukName = buk.bukName
			}
			buk.curCount = 0
		}
	}

	buk.Unlock()

	if len(pts) > 0 && uploadFn != nil {
		_ = uploadFn(cat, bukName, pts)
	}

	return added
}

func newBucket(cat point.Category, name string, interval time.Duration,
	count int, keepValue bool, uploadFn UploadFunc, gTags [][2]string,
	maxTagGroups, maxSeries int,
) *bucket {
	return &bucket{
		bukName:      name,
		interval:     interval,
		keepValue:    keepValue,
		countLimit:   count,
		groups:       map[uint64][]*tagNameGroup{},
		maxTagGroups: maxTagGroups,
		maxSeries:    maxSeries,
		uploadFn:     uploadFn,
		category:     cat,
		globalTags:   gTags,
	}
}

func conv2Pt(b *bucket, tagsName []string, aggTF *aggFields) (*point.Point, bool) {
	if len(tagsName) != len(aggTF.tags) {
		return nil, false
	}
	tags := map[string]string{}

	for idx := range b.globalTags {
		tags[b.globalTags[idx][0]] = b.globalTags[idx][1]
	}

	for k, v := range b.extraTags {
		tags[k] = v
	}

	for i := 0; i < len(tagsName); i++ {
		tags[tagsName[i]] = aggTF.tags[i]
	}

	fields := map[string]any{}
	for k, v := range aggTF.fields {
		if v != nil {
			fields[k] = v.Value()
		}
	}

	fieldsKV := point.NewTags(tags)
	fieldsKV = append(fieldsKV, point.NewKVs(fields)...)

	opt := utils.PtCatOption(b.category)

	pt := point.NewPoint(b.bukName, fieldsKV, opt...)
	return pt, true
}

// 结束聚合.
func endAgg(b *bucket) []*point.Point {
	pts := []*point.Point{}

	for _, entries := range b.groups {
		for _, entry := range entries {
			if entry == nil || entry.group == nil {
				continue
			}
			for _, bucketList := range entry.group.timeline {
				for _, tl := range bucketList {
					if pt, ok := conv2Pt(b, entry.tagsName, tl); ok {
						pts = append(pts, pt)
					}
				}
			}
		}
	}

	if !b.keepValue {
		b.groups = map[uint64][]*tagNameGroup{}
		b.groupCount = 0
		b.seriesCount = 0
		b.curCount = 0
	}

	return pts
}

func isValidAggAction(action string) bool {
	switch action {
	case "avg", "sum", "min", "max", "set":
		return true
	default:
		return false
	}
}

type aggMetric interface {
	Append(any)
	Value() any
}

func NewAggMetric(name, action string) (aggMetric, bool) {
	switch action {
	case "avg":
		return &avgMetric{}, true
	case "sum":
		return &sumMetric{}, true
	case "min":
		return &minMetric{}, true
	case "max":
		return &maxMetric{}, true
	case "set":
		return &setMetric{}, true
	default:
		return nil, false
	}
}

type avgMetric struct {
	sum   float64
	count float64
}

func (f *avgMetric) Append(v any) {
	f.sum += cast.ToFloat64(v)
	f.count++
}

func (f *avgMetric) Value() any {
	return f.sum / f.count
}

type sumMetric struct {
	sum float64
}

func (f *sumMetric) Append(v any) {
	f.sum += cast.ToFloat64(v)
}

func (f *sumMetric) Value() any {
	return f.sum
}

type minMetric struct {
	inserted bool
	min      float64
}

func (f *minMetric) Append(v any) {
	min := cast.ToFloat64(v)

	if f.inserted {
		if f.min > min {
			f.min = min
		}
	} else {
		f.min = min
		f.inserted = true
	}
}

func (f *minMetric) Value() any {
	return f.min
}

type maxMetric struct {
	inserted bool
	max      float64
}

func (f *maxMetric) Append(v any) {
	max := cast.ToFloat64(v)
	if !f.inserted || f.max < max {
		f.max = max
		f.inserted = true
	}
}

func (f *maxMetric) Value() any {
	return f.max
}

type setMetric struct {
	set float64
}

func (f *setMetric) Append(v any) {
	f.set = cast.ToFloat64(v)
}

func (f *setMetric) Value() any {
	return f.set
}
