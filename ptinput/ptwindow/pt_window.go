// Package ptwindow impl pt context window
package ptwindow

import (
	"fmt"
	"sync"

	"github.com/GuanceCloud/cliutils/point"
)

func PutbackPoints(pts ...*point.Point) {
	if ptPool := point.GetPointPool(); ptPool != nil {
		for _, pt := range pts {
			if pt != nil && pt.HasFlag(point.Ppooled) {
				ptPool.Put(pt)
			}
		}
	}
}

type PtRing struct {
	ring []*point.Point
	pos  int

	elemLimit int
}

func (w *PtRing) put(pt *point.Point) {
	if w.pos >= len(w.ring) {
		w.pos = 0
	}

	if w.ring[w.pos] != nil {
		PutbackPoints(w.ring[w.pos])
	}
	w.ring[w.pos] = pt

	w.pos++
}

func (w *PtRing) clean() []*point.Point {
	if w == nil || len(w.ring) == 0 {
		return nil
	}

	var r []*point.Point
	pos := w.pos
	if pos < 0 || pos > len(w.ring) {
		pos = 0
	}

	for i := pos; i < len(w.ring); i++ {
		if w.ring[i] != nil {
			r = append(r, w.ring[i])
			w.ring[i] = nil
		}
	}
	for i := 0; i < pos; i++ {
		if w.ring[i] != nil {
			r = append(r, w.ring[i])
			w.ring[i] = nil
		}
	}
	w.pos = 0
	return r
}

func NewRing(elem int) (*PtRing, error) {
	if elem <= 0 {
		return nil, fmt.Errorf("invalid ring size: %d", elem)
	}

	return &PtRing{
		ring:      make([]*point.Point, elem),
		elemLimit: elem,
	}, nil
}

type PtWindow struct {
	ringBefore *PtRing

	hit int // default 0

	before int
	after  int

	disableInsert bool
	sync.Mutex
}

func (w *PtWindow) deprecated() {
	w.Lock()
	defer w.Unlock()
	w.disableInsert = true

	if w.ringBefore != nil {
		pts := w.ringBefore.clean()
		PutbackPoints(pts...)
	}
}

func (w *PtWindow) Move(pt *point.Point) []*point.Point {
	w.Lock()
	defer w.Unlock()

	return w.moveLocked(pt)
}

// MoveWithHit atomically applies a point's hit flag (if any) and advances the
// window under a single lock acquisition so concurrent goroutines cannot steal
// another point's window_hit() before its own Move() runs.
func (w *PtWindow) MoveWithHit(pt *point.Point, hit bool) []*point.Point {
	w.Lock()
	defer w.Unlock()

	if hit {
		w.hit = w.after
	}
	return w.moveLocked(pt)
}

func (w *PtWindow) moveLocked(pt *point.Point) []*point.Point {
	if w.hit > 0 {
		w.hit--
		var rst []*point.Point
		if w.ringBefore != nil {
			if v := w.ringBefore.clean(); len(v) > 0 {
				rst = append(rst, v...)
			}
		}
		if pt != nil {
			rst = append(rst, pt)
		}
		return rst
	} else if w.ringBefore != nil && !w.disableInsert {
		w.ringBefore.put(pt)
	}

	return nil
}

func (w *PtWindow) Hit() {
	w.Lock()
	w.hit = w.after
	w.Unlock()
}

func NewWindow(before int, after int) *PtWindow {
	if before < 0 {
		before = 0
	}
	if after < 0 {
		after = 0
	}
	w := &PtWindow{
		ringBefore: nil,
		before:     before,
		after:      after,
	}

	if before > 0 {
		w.ringBefore, _ = NewRing(before)
	}

	return w
}
