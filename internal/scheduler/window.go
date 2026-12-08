package scheduler

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// DST: a repeated time resolves to its first occurrence, a skipped one to the jump.
type Window struct {
	start, end int // minutes after local midnight
	set        bool
}

func ParseWindow(s string) (Window, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Window{}, nil
	}
	a, b, ok := strings.Cut(s, "-")
	if !ok {
		return Window{}, fmt.Errorf("window %q: want \"HH:MM-HH:MM\" (a single time is not a window; use \"\" for any time)", s)
	}
	start, err := parseClock(strings.TrimSpace(a))
	if err != nil {
		return Window{}, fmt.Errorf("window %q: start: %w", s, err)
	}
	end, err := parseClock(strings.TrimSpace(b))
	if err != nil {
		return Window{}, fmt.Errorf("window %q: end: %w", s, err)
	}
	if start == end {
		return Window{}, fmt.Errorf("window %q: start and end are equal; use \"\" for any time", s)
	}
	return Window{start: start, end: end, set: true}, nil
}

func MustParseWindow(s string) Window {
	w, err := ParseWindow(s)
	if err != nil {
		panic(err)
	}
	return w
}

func parseClock(s string) (int, error) {
	hh, mm, ok := strings.Cut(s, ":")
	if !ok || len(hh) != 2 || len(mm) != 2 {
		return 0, fmt.Errorf("%q is not HH:MM", s)
	}
	h, err1 := strconv.Atoi(hh)
	m, err2 := strconv.Atoi(mm)
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, fmt.Errorf("%q is not a valid time of day (00:00-23:59)", s)
	}
	return h*60 + m, nil
}

func (w Window) IsAnyTime() bool { return !w.set }

func (w Window) String() string {
	if !w.set {
		return ""
	}
	return fmt.Sprintf("%02d:%02d-%02d:%02d", w.start/60, w.start%60, w.end/60, w.end%60)
}

func (w Window) Describe() string {
	if !w.set {
		return "any time"
	}
	return w.String()
}

func (w Window) Contains(t time.Time) bool {
	if !w.set {
		return true
	}
	y, m, d := t.Date()
	// An occurrence that wraps past midnight starts on the previous local date.
	for _, offset := range []int{-1, 0} {
		s, e := w.occurrence(y, m, d+offset, t.Location())
		if !t.Before(s) && t.Before(e) {
			return true
		}
	}
	return false
}

func (w Window) Next(t time.Time) time.Time {
	if w.Contains(t) {
		return t
	}
	y, m, d := t.Date()
	// A window can be skipped on a DST day, so look a few days ahead.
	for offset := 0; offset < 4; offset++ {
		s, e := w.occurrence(y, m, d+offset, t.Location())
		if e.After(s) && !s.Before(t) {
			return s
		}
	}
	return time.Time{}
}

func (w Window) occurrence(y int, m time.Month, d int, loc *time.Location) (start, end time.Time) {
	start = resolveWallClock(y, m, d, w.start, loc)
	if w.end > w.start {
		end = resolveWallClock(y, m, d, w.end, loc)
	} else {
		end = resolveWallClock(y, m, d+1, w.end, loc)
	}
	return start, end
}

// resolveWallClock: first instant at that wall time, or the jump if skipped (time.Date guarantees neither).
func resolveWallClock(y int, m time.Month, d, minutes int, loc *time.Location) time.Time {
	wall := time.Date(y, m, d, minutes/60, minutes%60, 0, 0, time.UTC).Unix()

	offsets := map[int]bool{}
	for _, probe := range []int64{wall - 86400, wall, wall + 86400} {
		_, off := time.Unix(probe, 0).In(loc).Zone()
		offsets[off] = true
	}

	var best time.Time
	var latestCandidate int64
	found := false
	first := true
	for off := range offsets {
		u := wall - int64(off)
		if first || u > latestCandidate {
			latestCandidate, first = u, false
		}
		t := time.Unix(u, 0).In(loc)
		if _, actual := t.Zone(); actual == off {
			if !found || t.Before(best) {
				best, found = t, true
			}
		}
	}
	if found {
		return best
	}
	// Skipped wall time: the jump starts the zone period of the latest candidate.
	start, _ := time.Unix(latestCandidate, 0).In(loc).ZoneBounds()
	return start
}
