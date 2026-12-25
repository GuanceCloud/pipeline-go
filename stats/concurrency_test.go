// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

// Package stats used to record pl metrics
package stats

import (
	"sync"
	"testing"
	"time"
)

type reentrantStats struct{ Stats }

func (s *reentrantStats) WriteMetric(map[string]string, float64, float64, float64, time.Duration) {
	SetStats(s)
}

func TestConcurrentStatsReplacementAndReentry(t *testing.T) {
	old := currentStats()
	defer SetStats(old)
	recorder := &reentrantStats{}
	SetStats(recorder)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 1000; j++ {
				SetStats(recorder)
				WriteMetric(nil, 1, 0, 0, 0)
				SetStats(nil)
			}
		}()
	}
	wg.Wait()
}

func TestEventReadLimitAndTags(t *testing.T) {
	rec := newRecEvent(3, []string{"namespace", "category", "name", "env"})
	for range 3 {
		rec.Write(&ChangeEvent{}, map[string]string{"namespace": "local", "env": "test"})
	}
	got := rec.Read(make([]*ChangeEvent, 0, 1))
	if len(got) != 1 || len(rec.ch) != 2 {
		t.Fatalf("read %d, left %d", len(got), len(rec.ch))
	}
	if tags := got[0].extraTags; len(tags) != 1 || tags[0] != [2]string{"env", "test"} {
		t.Fatalf("extra tags %v", tags)
	}
}

func TestConcurrentEventReadWrite(t *testing.T) {
	rec := newRecEvent(1, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 1000 {
			rec.Write(&ChangeEvent{}, nil)
		}
	}()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	batch := make([]*ChangeEvent, 0, 1)
	for {
		select {
		case <-done:
			return
		case <-timer.C:
			t.Fatal("writer blocked after reader drained the channel")
		default:
			rec.Read(batch)
		}
	}
}
