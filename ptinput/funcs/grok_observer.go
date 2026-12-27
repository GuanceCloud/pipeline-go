// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"runtime/debug"
	"sync/atomic"
	"time"

	"github.com/GuanceCloud/grok"
)

type GrokRunInfo struct {
	ScriptName     string
	Line           int
	Column         int
	PatternHash    uint64
	Path           string
	FallbackReason string
	WorkUnits      int
	Cost           time.Duration
	InputBytes     int
	Matched        bool
}

type GrokRunObserver func(info GrokRunInfo)

var grokRunObserver atomic.Pointer[GrokRunObserver]

// SetGrokRunObserver registers an optional process-wide observer for Grok
// executions. Passing nil clears the observer so the hot path performs only a
// single atomic pointer load with zero allocations or timing overhead.
func SetGrokRunObserver(observer GrokRunObserver) {
	if observer == nil {
		grokRunObserver.Store(nil)
		return
	}
	fn := observer
	grokRunObserver.Store(&fn)
}

// SetSlowGrokObserver registers an observer that invokes onSlow only when a
// Grok execution takes at least threshold (or on every run if threshold <= 0).
// Passing nil clears the active observer with zero hot-path overhead.
func SetSlowGrokObserver(threshold time.Duration, onSlow GrokRunObserver) {
	if onSlow == nil {
		SetGrokRunObserver(nil)
		return
	}
	if threshold <= 0 {
		SetGrokRunObserver(onSlow)
		return
	}
	SetGrokRunObserver(func(info GrokRunInfo) {
		if info.Cost >= threshold {
			onSlow(info)
		}
	})
}

func currentGrokRunObserver() GrokRunObserver {
	p := grokRunObserver.Load()
	if p == nil {
		return nil
	}
	return *p
}

func observeGrokRun(observer GrokRunObserver, scriptName string, line, column int, meta grok.RunMeta, inputBytes int, matched bool, start time.Time) {
	if observer == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			l.Errorf("grok run observer panic: %v\n%s", r, debug.Stack())
		}
	}()

	observer(GrokRunInfo{
		ScriptName:     scriptName,
		Line:           line,
		Column:         column,
		PatternHash:    meta.PatternHash,
		Path:           meta.Path.String(),
		FallbackReason: meta.FallbackReason.String(),
		WorkUnits:      meta.WorkUnits,
		Cost:           time.Since(start),
		InputBytes:     inputBytes,
		Matched:        matched,
	})
}

func observeGrokRejected(observer GrokRunObserver, scriptName string, line, column int, patternHash uint64, inputBytes int, reason string) {
	if observer == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			l.Errorf("grok run observer panic: %v\n%s", r, debug.Stack())
		}
	}()

	observer(GrokRunInfo{
		ScriptName:     scriptName,
		Line:           line,
		Column:         column,
		PatternHash:    patternHash,
		Path:           grok.RunPathRegexp.String(),
		FallbackReason: reason,
		WorkUnits:      0,
		Cost:           0,
		InputBytes:     inputBytes,
		Matched:        false,
	})
}
