package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/jfhack/refresher/internal/state"
)

func TestStatusListsOnlyImagesInUse(t *testing.T) {
	st := state.New()
	st.Image("docker.io/library/nginx:1.31").Projects = []string{"web"}
	st.Image("docker.io/library/nginx:1.30")
	st.Image("docker.io/library/redis:7")

	var out bytes.Buffer
	(&statusView{w: &out, now: time.Now()}).render(st, "/state.json")
	got := out.String()

	for _, want := range []string{"  nginx:1.31\n", "used by web", "  no longer used, not checked: nginx:1.30, redis:7\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "  nginx:1.30\n") {
		t.Errorf("an unused image got a full entry:\n%s", got)
	}
}

func TestStatusShowsBuilds(t *testing.T) {
	now := time.Now()
	st := state.New()
	st.Image("docker.io/library/node:26").Projects = []string{"app"}
	p := st.Project("app")
	p.Phase, p.Waiting, p.BuildStarted = state.PhasePending, "build", now.Add(-5*time.Minute)
	p.Outdated = []string{"docker.io/library/app-web:latest", "docker.io/library/node:26"}
	p.Builds = map[string]*state.Build{"web": {ImageID: "sha256:1", Bases: map[string]string{"docker.io/library/node:26": "sha256:a"}}}
	p.BuildError = "exit status 1: failed to solve"

	var out bytes.Buffer
	(&statusView{w: &out, now: now}).render(st, "/state.json")
	got := out.String()
	for _, want := range []string{"app: pending, building since", "app-web:latest (rebuilt, not deployed yet)", "build error: exit status 1", "web is rebuilt on a new node:26\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

func TestRelSpan(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0:                             "",
		20 * time.Second:              "",
		17 * time.Minute:              "17m",
		5*time.Hour + 17*time.Minute:  "5h17m",
		23*time.Hour + 59*time.Minute: "23h59m",
		24 * time.Hour:                "1d",
		24*time.Hour + 20*time.Minute: "1d",
		86*time.Hour + 17*time.Minute: "3d14h",
		86*time.Hour + 45*time.Minute: "3d15h",
		47*time.Hour + 40*time.Minute: "2d",
		400 * time.Hour:               "16d16h",
	} {
		if got := relSpan(d); got != want {
			t.Errorf("relSpan(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestStatusWhen(t *testing.T) {
	now := time.Date(2026, 12, 12, 18, 0, 0, 0, time.Local)
	v := &statusView{now: now}
	for _, c := range []struct {
		at   time.Time
		want string
	}{
		{now.Add(-(86*time.Hour + 17*time.Minute)), "(3d14h ago)"},
		{now.Add(-(5*time.Hour + 17*time.Minute)), "(5h17m ago)"},
		{now.Add(30 * time.Hour), "(in 1d6h)"},
		{now.Add(10 * time.Second), "(now)"},
		{time.Time{}, "never"},
	} {
		if got := v.when(c.at); !strings.HasSuffix(got, c.want) {
			t.Errorf("when(%v) = %q, want suffix %q", c.at, got, c.want)
		}
	}
}
