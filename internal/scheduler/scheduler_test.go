package scheduler

import (
	"fmt"
	"testing"
	"time"
)

type sim struct {
	t        *testing.T
	loc      *time.Location
	ref      string
	timeline []change
	deb      Debounce
	localID  string
	localDg  []string
	projects map[string]*simProject
	pulls    []event
	deploys  []event
}

type change struct {
	at     time.Time
	digest string
}

type event struct {
	at      time.Time
	project string
	digest  string
}

type simProject struct {
	stable    time.Duration
	window    Window
	runningID string
	runningDg []string
}

func newSim(t *testing.T, initial string) *sim {
	loc, err := time.LoadLocation("Europe/Madrid")
	if err != nil {
		t.Fatal(err)
	}
	return &sim{t: t, loc: loc, ref: "docker.io/library/nginx:1.31", localID: "id-" + initial, localDg: []string{initial}, projects: map[string]*simProject{}}
}

func (s *sim) at(day, hour, minute int) time.Time {
	return time.Date(2026, 6, 10+day, hour, minute, 0, 0, s.loc)
}

func (s *sim) project(name string, stable time.Duration, window string, running string) {
	s.projects[name] = &simProject{stable: stable, window: MustParseWindow(window), runningID: "id-" + running, runningDg: []string{running}}
}

func (s *sim) change(at time.Time, digest string) {
	s.timeline = append(s.timeline, change{at, digest})
}

func (s *sim) remoteAt(now time.Time) string {
	cur := ""
	for _, c := range s.timeline {
		if !c.at.After(now) {
			cur = c.digest
		}
	}
	return cur
}

func (s *sim) situation(now time.Time) Situation {
	sit := Situation{Now: now, Images: map[string]ImageInfo{
		s.ref: {Debounce: s.deb, Ref: s.ref, LocalID: s.localID, LocalDigests: s.localDg},
	}}
	for name, p := range s.projects {
		sit.Projects = append(sit.Projects, ProjectInfo{Name: name, Stable: p.stable, Window: p.window,
			Services: []ServiceInfo{{Service: "web", Ref: s.ref, ImageID: p.runningID, ImageDigests: p.runningDg}}})
	}
	return sit
}

func (s *sim) run(from, to time.Time) {
	for now := from; now.Before(to); now = now.Add(time.Minute) {
		s.step(now)
	}
}

func (s *sim) runByWake(from, to time.Time) {
	now := from
	for range 10000 {
		next := s.step(now)
		for _, c := range s.timeline {
			if c.at.After(now) {
				if next.IsZero() || c.at.Before(next) {
					next = c.at
				}
				break
			}
		}
		if next.IsZero() || !next.Before(to) {
			return
		}
		switch {
		case next.Before(now):
			s.t.Fatalf("Wake %v is before now %v", next, now)
		case next.Equal(now): // the daemon's minimum sleep, at the sim's resolution
			next = now.Add(time.Minute)
		}
		now = next
	}
	s.t.Fatal("runByWake does not advance")
}

func (s *sim) step(now time.Time) time.Time {
	if dg := s.remoteAt(now); dg != "" {
		s.deb.Observe(dg, now)
	}
	d := s.situation(now).Decide()
	if len(d.Pulls) > 0 {
		s.localID, s.localDg = "id-"+s.deb.RemoteDigest, []string{s.deb.RemoteDigest}
		s.pulls = append(s.pulls, event{at: now, digest: s.deb.RemoteDigest})
		d = s.situation(now).Decide()
	}
	if d.Redeploy != "" {
		p := s.projects[d.Redeploy]
		p.runningID, p.runningDg = s.localID, s.localDg
		s.deploys = append(s.deploys, event{at: now, project: d.Redeploy, digest: s.localDg[0]})
	}
	return d.Wake
}

func (s *sim) expect(kind string, got []event, want ...event) {
	s.t.Helper()
	if len(got) != len(want) {
		s.t.Fatalf("%s: got %s, want %s", kind, fmtEvents(got), fmtEvents(want))
	}
	for i := range want {
		if !got[i].at.Equal(want[i].at) || got[i].digest != want[i].digest || (want[i].project != "" && got[i].project != want[i].project) {
			s.t.Fatalf("%s: got %s, want %s", kind, fmtEvents(got), fmtEvents(want))
		}
	}
}

func fmtEvents(es []event) string {
	out := "["
	for _, e := range es {
		out += fmt.Sprintf(" %s %s %s;", e.at.Format("01-02 15:04"), e.project, e.digest)
	}
	return out + " ]"
}

// Reference example: stable = 1h, changes at 18:13, 18:46, 19:35: one redeploy at 20:35.
func TestReferenceExampleAnyTime(t *testing.T) {
	s := newSim(t, "A")
	s.project("web", time.Hour, "", "A")
	s.change(s.at(0, 0, 0), "A")
	s.change(s.at(0, 18, 13), "B")
	s.change(s.at(0, 18, 46), "C")
	s.change(s.at(0, 19, 35), "D")
	s.deb = Debounce{RemoteDigest: "A", ChangedAt: s.at(-1, 0, 0)}
	s.run(s.at(0, 12, 0), s.at(1, 12, 0))
	s.expect("pulls", s.pulls, event{at: s.at(0, 20, 35), digest: "D"})
	s.expect("redeploys", s.deploys, event{at: s.at(0, 20, 35), project: "web", digest: "D"})
}

func TestReferenceExampleWithWindow(t *testing.T) {
	s := newSim(t, "A")
	s.project("web", time.Hour, "00:00-04:00", "A")
	s.change(s.at(0, 0, 0), "A")
	s.change(s.at(0, 18, 13), "B")
	s.change(s.at(0, 18, 46), "C")
	s.change(s.at(0, 19, 35), "D")
	s.deb = Debounce{RemoteDigest: "A", ChangedAt: s.at(-1, 0, 0)}
	s.run(s.at(0, 12, 0), s.at(1, 12, 0))
	s.expect("pulls", s.pulls, event{at: s.at(0, 20, 35), digest: "D"})
	s.expect("redeploys", s.deploys, event{at: s.at(1, 0, 0), project: "web", digest: "D"})
}

func TestReferenceExampleLateChange(t *testing.T) {
	s := newSim(t, "A")
	s.project("web", time.Hour, "00:00-04:00", "A")
	s.change(s.at(0, 0, 0), "A")
	s.change(s.at(0, 18, 13), "B")
	s.change(s.at(0, 18, 46), "C")
	s.change(s.at(0, 19, 35), "D")
	s.change(s.at(0, 23, 30), "E")
	s.deb = Debounce{RemoteDigest: "A", ChangedAt: s.at(-1, 0, 0)}
	s.run(s.at(0, 12, 0), s.at(1, 12, 0))
	s.expect("pulls", s.pulls, event{at: s.at(0, 20, 35), digest: "D"}, event{at: s.at(1, 0, 30), digest: "E"})
	s.expect("redeploys", s.deploys, event{at: s.at(1, 0, 30), project: "web", digest: "E"})
}

func TestFlipFlopWithinStable(t *testing.T) {
	s := newSim(t, "A")
	s.project("web", time.Hour, "", "A")
	s.change(s.at(0, 0, 0), "A")
	s.change(s.at(0, 10, 0), "B")
	s.change(s.at(0, 10, 30), "A")
	s.deb = Debounce{RemoteDigest: "A", ChangedAt: s.at(-1, 0, 0)}
	s.run(s.at(0, 9, 0), s.at(0, 16, 0))
	s.expect("pulls", s.pulls)
	s.expect("redeploys", s.deploys)
}

func TestFlipFlopAfterPull(t *testing.T) {
	s := newSim(t, "A")
	s.project("web", time.Hour, "03:00-04:00", "A")
	s.change(s.at(0, 0, 0), "A")
	s.change(s.at(0, 10, 0), "B")
	s.change(s.at(0, 12, 0), "A")
	s.deb = Debounce{RemoteDigest: "A", ChangedAt: s.at(-1, 0, 0)}
	s.run(s.at(0, 9, 0), s.at(1, 6, 0))
	s.expect("pulls", s.pulls, event{at: s.at(0, 11, 0), digest: "B"}, event{at: s.at(0, 13, 0), digest: "A"})
	s.expect("redeploys", s.deploys)
}

func TestSharedImageUsesSmallestStableForPull(t *testing.T) {
	s := newSim(t, "A")
	s.project("fast", 30*time.Minute, "", "A")
	s.project("slow", 2*time.Hour, "", "A")
	s.change(s.at(0, 0, 0), "A")
	s.change(s.at(0, 10, 0), "B")
	s.deb = Debounce{RemoteDigest: "A", ChangedAt: s.at(-1, 0, 0)}
	s.run(s.at(0, 9, 0), s.at(0, 16, 0))
	s.expect("pulls", s.pulls, event{at: s.at(0, 10, 30), digest: "B"})
	s.expect("redeploys", s.deploys,
		event{at: s.at(0, 10, 30), project: "fast", digest: "B"},
		event{at: s.at(0, 12, 0), project: "slow", digest: "B"})
}

func TestWakeMatchesMinuteByMinute(t *testing.T) {
	scenarios := map[string]func(s *sim) (from, to time.Time){
		"reference any time": func(s *sim) (time.Time, time.Time) {
			s.project("app", time.Hour, "", "A")
			s.change(s.at(0, 18, 13), "B")
			s.change(s.at(0, 18, 46), "C")
			s.change(s.at(0, 19, 35), "D")
			return s.at(0, 18, 0), s.at(1, 6, 0)
		},
		"reference with window and late change": func(s *sim) (time.Time, time.Time) {
			s.project("app", time.Hour, "00:00-04:00", "A")
			s.change(s.at(0, 18, 13), "B")
			s.change(s.at(0, 18, 46), "C")
			s.change(s.at(0, 19, 35), "D")
			s.change(s.at(0, 23, 30), "E")
			return s.at(0, 18, 0), s.at(2, 6, 0)
		},
		"two projects ready at once": func(s *sim) (time.Time, time.Time) {
			s.project("a", time.Hour, "", "A")
			s.project("b", time.Hour, "", "A")
			s.change(s.at(0, 10, 0), "B")
			return s.at(0, 9, 0), s.at(0, 16, 0)
		},
		"shared image, mixed stable, window": func(s *sim) (time.Time, time.Time) {
			s.project("fast", 30*time.Minute, "", "A")
			s.project("slow", 2*time.Hour, "22:00-02:00", "A")
			s.change(s.at(0, 10, 0), "B")
			s.change(s.at(0, 10, 20), "A")
			s.change(s.at(0, 15, 7), "C")
			return s.at(0, 9, 0), s.at(1, 12, 0)
		},
	}
	for name, setup := range scenarios {
		t.Run(name, func(t *testing.T) {
			byMinute, byWake := newSim(t, "A"), newSim(t, "A")
			from, to := setup(byMinute)
			setup(byWake)
			byMinute.deb = Debounce{RemoteDigest: "A", ChangedAt: from.Add(-24 * time.Hour)}
			byWake.deb = byMinute.deb
			byMinute.run(from, to)
			byWake.runByWake(from, to)
			if len(byMinute.deploys) == 0 {
				t.Fatal("scenario has no redeploys")
			}
			byWake.expect("pulls", byWake.pulls, byMinute.pulls...)
			byWake.expect("redeploys", byWake.deploys, byMinute.deploys...)
		})
	}
}

func TestWakeIsZeroWhenNothingIsScheduled(t *testing.T) {
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	img := ImageInfo{Debounce: Debounce{RemoteDigest: "A", ChangedAt: now.Add(-time.Hour)}, Ref: "r", LocalID: "id-A", LocalDigests: []string{"A"}}
	svc := ServiceInfo{Service: "web", Ref: "r", ImageID: "id-A", ImageDigests: []string{"A"}}
	d := Situation{Now: now, Images: map[string]ImageInfo{"r": img}, Projects: []ProjectInfo{{Name: "p", Stable: time.Hour, Services: []ServiceInfo{svc}}}}.Decide()
	if !d.Wake.IsZero() {
		t.Errorf("Wake = %v, want zero", d.Wake)
	}
}

func TestOutdatedByManualPull(t *testing.T) {
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	img := ImageInfo{Debounce: Debounce{RemoteDigest: "B", ChangedAt: now.Add(-24 * time.Hour)}, Ref: "r", LocalID: "id-B", LocalDigests: []string{"B"}}
	svc := ServiceInfo{Service: "web", Ref: "r", ImageID: "id-A", ImageDigests: []string{"A"}}
	d := Situation{Now: now, Images: map[string]ImageInfo{"r": img}, Projects: []ProjectInfo{{Name: "p", Stable: time.Hour, Services: []ServiceInfo{svc}}}}.Decide()
	if d.Redeploy != "p" || len(d.Pulls) != 0 {
		t.Errorf("decision = %+v", d)
	}
	svc.ImageID, svc.ImageDigests = "id-B", []string{"B"}
	d = Situation{Now: now, Images: map[string]ImageInfo{"r": img}, Projects: []ProjectInfo{{Name: "p", Stable: time.Hour, Services: []ServiceInfo{svc}}}}.Decide()
	if d.Redeploy != "" || d.Projects["p"].Pending {
		t.Errorf("up to date project must not be pending: %+v", d)
	}
}

func TestNeverCheckedIsNeverOutdated(t *testing.T) {
	img := ImageInfo{Ref: "r", LocalID: "id-B", LocalDigests: []string{"B"}}
	if Outdated(ServiceInfo{Ref: "r", ImageID: "id-A"}, img) {
		t.Error("an image without a successful registry check must not be outdated")
	}
}

func TestWaitReasonsAndBackoff(t *testing.T) {
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	img := ImageInfo{Debounce: Debounce{RemoteDigest: "B", ChangedAt: now.Add(-2 * time.Hour)}, Ref: "r", LocalID: "id-B", LocalDigests: []string{"B"}}
	svc := ServiceInfo{Service: "web", Ref: "r", ImageID: "id-A", ImageDigests: []string{"A"}}
	p := ProjectInfo{Name: "p", Stable: time.Hour, Services: []ServiceInfo{svc}, BackoffUntil: now.Add(time.Minute)}
	d := Situation{Now: now, Images: map[string]ImageInfo{"r": img}, Projects: []ProjectInfo{p}}.Decide()
	if d.Projects["p"].Waiting != WaitBackoff || d.Redeploy != "" {
		t.Errorf("backoff: %+v", d.Projects["p"])
	}
	p.BackoffUntil = time.Time{}
	p.Window = MustParseWindow("03:00-04:00")
	d = Situation{Now: now, Images: map[string]ImageInfo{"r": img}, Projects: []ProjectInfo{p}}.Decide()
	if pd := d.Projects["p"]; pd.Waiting != WaitWindow || !pd.NextWindow.Equal(time.Date(2026, 6, 11, 3, 0, 0, 0, time.UTC)) {
		t.Errorf("window: %+v", pd)
	}
	img.LocalDigests, img.LocalID, img.BackoffUntil = []string{"A"}, "id-A", now.Add(time.Hour)
	d = Situation{Now: now, Images: map[string]ImageInfo{"r": img}, Projects: []ProjectInfo{p}}.Decide()
	if len(d.Pulls) != 0 || d.Projects["p"].Waiting != WaitPull {
		t.Errorf("pull backoff: %+v %+v", d.Pulls, d.Projects["p"])
	}
}

func TestBackoffDelays(t *testing.T) {
	b := DefaultBackoff()
	want := []time.Duration{30 * time.Minute, time.Hour, 2 * time.Hour, 4 * time.Hour, 6 * time.Hour, 6 * time.Hour}
	for i, w := range want {
		if got := b.Delay(i + 1); got != w {
			t.Errorf("Delay(%d) = %s, want %s", i+1, got, w)
		}
	}
}

func TestDebounceObserve(t *testing.T) {
	var d Debounce
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if !d.Observe("A", t0) || d.ChangedAt != t0 {
		t.Fatal("first observation must start the timer")
	}
	if d.Observe("A", t0.Add(time.Hour)) || d.ChangedAt != t0 {
		t.Fatal("same digest must not restart the timer")
	}
	if !d.Observe("B", t0.Add(2*time.Hour)) || !d.ChangedAt.Equal(t0.Add(2*time.Hour)) {
		t.Fatal("new digest must restart the timer")
	}
}

func TestLongGapIsItsOwnChange(t *testing.T) {
	setup := func(window string) *sim {
		s := newSim(t, "A")
		s.project("web", time.Hour, window, "A")
		s.change(s.at(0, 0, 0), "A")
		s.change(s.at(0, 17, 13), "B")
		s.change(s.at(0, 18, 46), "C")
		s.change(s.at(0, 19, 35), "D")
		s.deb = Debounce{RemoteDigest: "A", ChangedAt: s.at(-1, 0, 0)}
		s.run(s.at(0, 12, 0), s.at(1, 12, 0))
		return s
	}
	s := setup("")
	s.expect("pulls", s.pulls, event{at: s.at(0, 18, 13), digest: "B"}, event{at: s.at(0, 20, 35), digest: "D"})
	s.expect("redeploys", s.deploys, event{at: s.at(0, 18, 13), project: "web", digest: "B"}, event{at: s.at(0, 20, 35), project: "web", digest: "D"})

	s = setup("00:00-04:00")
	s.expect("pulls", s.pulls, event{at: s.at(0, 18, 13), digest: "B"}, event{at: s.at(0, 20, 35), digest: "D"})
	s.expect("redeploys", s.deploys, event{at: s.at(1, 0, 0), project: "web", digest: "D"})
}

func TestBuildDecisions(t *testing.T) {
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	node := "docker.io/library/node:26"
	changedAt := now.Add(-30 * time.Minute)
	nightly := MustParseWindow("02:00-05:00")
	sit := func(stable time.Duration, window Window, building bool, backoff time.Time, b BuildInfo, running string) Situation {
		b.Bases = []string{node}
		return Situation{Now: now, Bases: map[string]Debounce{node: {RemoteDigest: "new", ChangedAt: changedAt}},
			Projects: []ProjectInfo{{Name: "app", Stable: stable, Window: window, Building: building, BackoffUntil: backoff,
				Services: []ServiceInfo{{Service: "web", Ref: "docker.io/library/app-web:latest", ImageID: running, Build: &b}}}}}
	}
	builtFromOld := BuildInfo{TagID: "id-1", BuiltID: "id-1", BuiltFrom: map[string]string{node: "old"}}
	cases := []struct {
		name     string
		sit      Situation
		waiting  Wait
		pending  bool
		builds   []string
		redeploy string
	}{
		{"no record yet", sit(0, Window{}, false, time.Time{}, BuildInfo{TagID: "id-1"}, "id-1"), WaitNothing, false, nil, ""},
		{"same digest", sit(0, Window{}, false, time.Time{}, BuildInfo{TagID: "id-1", BuiltID: "id-1", BuiltFrom: map[string]string{node: "new"}}, "id-1"), WaitNothing, false, nil, ""},
		{"not stable yet", sit(time.Hour, Window{}, false, time.Time{}, builtFromOld, "id-1"), WaitStable, true, nil, ""},
		{"stable: build", sit(10*time.Minute, Window{}, false, time.Time{}, builtFromOld, "id-1"), WaitBuild, true, []string{"app"}, ""},
		{"builds outside the window", sit(0, nightly, false, time.Time{}, builtFromOld, "id-1"), WaitBuild, true, []string{"app"}, ""},
		{"already building", sit(0, Window{}, true, time.Time{}, builtFromOld, "id-1"), WaitBuild, true, nil, ""},
		{"backoff", sit(0, Window{}, false, now.Add(time.Hour), builtFromOld, "id-1"), WaitBackoff, true, nil, ""},
		{"built: deploy", sit(0, Window{}, false, time.Time{}, BuildInfo{TagID: "id-2", BuiltID: "id-2", BuiltFrom: map[string]string{node: "new"}}, "id-1"), WaitNothing, true, nil, "app"},
		{"built: deploy in the window", sit(0, nightly, false, time.Time{}, BuildInfo{TagID: "id-2", BuiltID: "id-2"}, "id-1"), WaitWindow, true, nil, ""},
		{"rebuilt by hand", sit(0, Window{}, false, time.Time{}, BuildInfo{TagID: "id-3", BuiltID: "id-1", BuiltFrom: map[string]string{node: "old"}}, "id-3"), WaitNothing, false, nil, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := c.sit.Decide()
			pd := d.Projects["app"]
			if pd.Waiting != c.waiting || pd.Pending != c.pending || fmt.Sprint(d.Builds) != fmt.Sprint(c.builds) || d.Redeploy != c.redeploy {
				t.Fatalf("got waiting=%q pending=%v builds=%v redeploy=%q, want %q %v %v %q", pd.Waiting, pd.Pending, d.Builds, d.Redeploy, c.waiting, c.pending, c.builds, c.redeploy)
			}
			if len(d.Pulls) > 0 {
				t.Fatalf("a base image is never pulled: %v", d.Pulls)
			}
			if len(c.builds) > 0 && fmt.Sprint(pd.Build) != "[web]" {
				t.Fatalf("build services = %v", pd.Build)
			}
		})
	}
}
