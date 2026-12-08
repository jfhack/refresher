package scheduler

import (
	"testing"
	"time"
	_ "time/tzdata" // hermetic zone data for the DST tests
)

func mustLoc(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func TestParseWindow(t *testing.T) {
	good := map[string]string{
		"":             "",
		"03:00-05:00":  "03:00-05:00",
		"22:00-02:00":  "22:00-02:00",
		" 00:00-04:00": "00:00-04:00",
		"23:59-00:00":  "23:59-00:00",
	}
	for in, want := range good {
		w, err := ParseWindow(in)
		if err != nil {
			t.Errorf("ParseWindow(%q): %v", in, err)
			continue
		}
		if w.String() != want {
			t.Errorf("ParseWindow(%q).String() = %q, want %q", in, w.String(), want)
		}
	}
	for _, in := range []string{"03:00", "3:00-5:00", "24:00-01:00", "01:60-02:00", "01:00-01:00", "abc", "01:00-", "-01:00"} {
		if _, err := ParseWindow(in); err == nil {
			t.Errorf("ParseWindow(%q) succeeded, want error", in)
		}
	}
}

func TestWindowContainsSimpleAndWrap(t *testing.T) {
	loc := mustLoc(t, "Europe/Madrid")
	at := func(h, m int) time.Time { return time.Date(2026, 6, 10, h, m, 0, 0, loc) }

	w := MustParseWindow("03:00-05:00")
	cases := []struct {
		t    time.Time
		want bool
	}{{at(2, 59), false}, {at(3, 0), true}, {at(4, 59), true}, {at(5, 0), false}}
	for _, c := range cases {
		if got := w.Contains(c.t); got != c.want {
			t.Errorf("%s Contains(%s) = %v, want %v", w, c.t.Format("15:04"), got, c.want)
		}
	}

	wrap := MustParseWindow("22:00-02:00")
	for _, c := range []struct {
		t    time.Time
		want bool
	}{{at(21, 59), false}, {at(22, 0), true}, {at(23, 59), true}, {at(0, 0), true}, {at(1, 59), true}, {at(2, 0), false}, {at(12, 0), false}} {
		if got := wrap.Contains(c.t); got != c.want {
			t.Errorf("%s Contains(%s) = %v, want %v", wrap, c.t.Format("15:04"), got, c.want)
		}
	}

	if !(Window{}).Contains(at(12, 0)) {
		t.Error("zero window must contain every instant")
	}
}

func TestWindowNext(t *testing.T) {
	loc := mustLoc(t, "Europe/Madrid")
	w := MustParseWindow("00:00-04:00")
	now := time.Date(2026, 6, 10, 20, 35, 0, 0, loc)
	want := time.Date(2026, 6, 11, 0, 0, 0, 0, loc)
	if got := w.Next(now); !got.Equal(want) {
		t.Errorf("Next(%s) = %s, want %s", now, got, want)
	}
	inside := time.Date(2026, 6, 11, 1, 0, 0, 0, loc)
	if got := w.Next(inside); !got.Equal(inside) {
		t.Errorf("Next(inside) = %s, want %s", got, inside)
	}
	wrap := MustParseWindow("22:00-02:00")
	if got, want := wrap.Next(time.Date(2026, 6, 10, 12, 0, 0, 0, loc)), time.Date(2026, 6, 10, 22, 0, 0, 0, loc); !got.Equal(want) {
		t.Errorf("wrap Next = %s, want %s", got, want)
	}
}

// Madrid, 2026-03-29: clocks jump from 02:00 CET to 03:00 CEST (01:00 UTC).
func TestWindowDSTSpringForwardMadrid(t *testing.T) {
	loc := mustLoc(t, "Europe/Madrid")

	inside := MustParseWindow("02:00-02:30")
	day := time.Date(2026, 3, 29, 0, 0, 0, 0, loc)
	for m := 0; m < 24*60; m++ {
		if ts := day.Add(time.Duration(m) * time.Minute); inside.Contains(ts) {
			t.Fatalf("window inside the skipped hour must not occur on 2026-03-29, but contains %s", ts)
		}
	}
	if got, want := inside.Next(day), time.Date(2026, 3, 30, 2, 0, 0, 0, loc); !got.Equal(want) {
		t.Errorf("Next = %s, want %s (next day)", got, want)
	}

	partial := MustParseWindow("02:30-04:00")
	jump := time.Date(2026, 3, 29, 1, 0, 0, 0, time.UTC).In(loc)
	if got := partial.Next(day); !got.Equal(jump) {
		t.Errorf("partial Next = %s, want %s", got.In(loc), jump.In(loc))
	}
	if partial.Contains(jump.Add(-time.Second)) || !partial.Contains(jump) || !partial.Contains(time.Date(2026, 3, 29, 3, 59, 0, 0, loc)) {
		t.Error("partial window should cover 03:00-04:00 CEST only")
	}
}

// Madrid, 2026-10-25: clocks go back 03:00 CEST → 02:00 CET, so 02:00-02:59 happens twice.
func TestWindowDSTFallBackMadrid(t *testing.T) {
	loc := mustLoc(t, "Europe/Madrid")
	w := MustParseWindow("02:15-02:45")
	firstPass := time.Date(2026, 10, 25, 0, 20, 0, 0, time.UTC).In(loc)  // 02:20 CEST
	secondPass := time.Date(2026, 10, 25, 1, 20, 0, 0, time.UTC).In(loc) // 02:20 CET
	if !w.Contains(firstPass) {
		t.Error("first 02:20 must be inside the window")
	}
	if w.Contains(secondPass) {
		t.Error("repeated 02:20 must not reopen the window")
	}
	if got, want := w.Next(time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC).In(loc)), time.Date(2026, 10, 25, 0, 15, 0, 0, time.UTC).In(loc); !got.Equal(want) {
		t.Errorf("Next = %s, want %s", got, want)
	}
	if got, want := w.Next(secondPass), time.Date(2026, 10, 26, 2, 15, 0, 0, loc); !got.Equal(want) {
		t.Errorf("Next after repeat = %s, want %s", got, want)
	}
	countOccurrenceStarts(t, w, time.Date(2026, 10, 24, 12, 0, 0, 0, loc), 24*time.Hour, 1)
}

// New York, 2026-03-08: clocks jump from 02:00 EST to 03:00 EDT.
func TestWindowDSTSpringForwardNewYork(t *testing.T) {
	loc := mustLoc(t, "America/New_York")
	w := MustParseWindow("02:00-03:00")
	day := time.Date(2026, 3, 8, 0, 0, 0, 0, loc)
	countOccurrenceStarts(t, w, day, 24*time.Hour, 0)
	if got, want := w.Next(day), time.Date(2026, 3, 9, 2, 0, 0, 0, loc); !got.Equal(want) {
		t.Errorf("Next = %s, want %s", got, want)
	}
}

// New York, 2026-11-01: clocks go back from 02:00 EDT to 01:00 EST (06:00 UTC).
func TestWindowDSTFallBackNewYork(t *testing.T) {
	loc := mustLoc(t, "America/New_York")

	short := MustParseWindow("01:30-01:45")
	if !short.Contains(time.Date(2026, 11, 1, 5, 35, 0, 0, time.UTC).In(loc)) { // 01:35 EDT
		t.Error("01:35 EDT must be inside")
	}
	if short.Contains(time.Date(2026, 11, 1, 6, 35, 0, 0, time.UTC).In(loc)) { // 01:35 EST
		t.Error("01:35 EST (repeated hour) must not be inside")
	}
	countOccurrenceStarts(t, short, time.Date(2026, 11, 1, 0, 0, 0, 0, loc), 24*time.Hour, 1)

	hour := MustParseWindow("01:00-02:00")
	countOccurrenceStarts(t, hour, time.Date(2026, 11, 1, 0, 0, 0, 0, loc), 24*time.Hour, 1)
	if !hour.Contains(time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC).In(loc)) {
		t.Error("01:30 EST is still inside the single 01:00 EDT - 02:00 EST occurrence")
	}
	if hour.Contains(time.Date(2026, 11, 1, 7, 0, 0, 0, time.UTC).In(loc)) {
		t.Error("02:00 EST closes the window")
	}
}

func countOccurrenceStarts(t *testing.T, w Window, from time.Time, span time.Duration, want int) {
	t.Helper()
	starts := 0
	prev := w.Contains(from.Add(-time.Minute))
	for ts := from; ts.Before(from.Add(span)); ts = ts.Add(time.Minute) {
		cur := w.Contains(ts)
		if cur && !prev {
			starts++
		}
		prev = cur
	}
	if starts != want {
		t.Errorf("window %s opened %d times from %s over %s, want %d", w, starts, from, span, want)
	}
}
