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
