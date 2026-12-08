package daemon

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jfhack/refresher/internal/compose"
	"github.com/jfhack/refresher/internal/config"
	"github.com/jfhack/refresher/internal/state"
)

const appRef = "docker.io/library/app-web:latest"

// appProject: web is built locally FROM node:26 and rebuilt by label.
func (h *harness) appProject() {
	h.publish("node:26", "a")
	h.fd.addImage("sha256:app-1", "app-web")
	h.fd.addService("app", "web", "app-web", "sha256:app-1", true, map[string]string{compose.LabelRebuild: "true"})
	h.cmds.builds = map[string]map[string]*compose.BuildSpec{"app": {"web": {Context: "/srv/app", Inline: "FROM node:26 AS build\nFROM build\n"}}}
}

func TestRebuildOnNewBaseImage(t *testing.T) {
	h := newHarness(t, nil)
	h.appProject()
	h.startup()
	h.run(5 * time.Minute)
	if n := h.cmds.count("build") + h.cmds.count("up") + h.cmds.count("pull"); n != 0 {
		t.Fatalf("nothing may happen while the base is unchanged: %v", h.cmds.calls)
	}
	rec := h.state().Projects["app"].Builds["web"]
	if rec == nil || rec.ImageID != "sha256:app-1" || rec.Bases["docker.io/library/node:26"] != dg("a") {
		t.Fatalf("record = %+v", rec)
	}
	if h.cmds.count("config") != 1 {
		t.Fatalf("docker compose config must be reused while the files don't change: %v", h.cmds.calls)
	}

	h.publish("node:26", "b")
	h.run(9 * time.Minute)
	if n := h.cmds.count("build"); n != 0 {
		t.Fatalf("no build before stable: %v", h.cmds.calls)
	}
	h.run(4 * time.Minute)
	if h.cmds.count("build app web") != 1 || h.cmds.count("up app web") != 1 || h.cmds.count("pull") != 0 {
		t.Fatalf("want one build, then one redeploy: %v", h.cmds.calls)
	}
	running := h.fd.runningImages("app", "web")
	p := h.state().Projects["app"]
	if len(running) != 1 || running[0] == "sha256:app-1" || p.Builds["web"].ImageID != running[0] || p.Builds["web"].Bases["docker.io/library/node:26"] != dg("b") {
		t.Fatalf("running %v, record %+v", running, p.Builds["web"])
	}
	if p.Phase != state.PhaseIdle || p.PreviousImages[appRef] != "sha256:app-1" || !p.BuildStarted.IsZero() {
		t.Fatalf("project = %+v", p)
	}
	h.run(30 * time.Minute)
	if h.cmds.count("build") != 1 || h.cmds.count("up") != 1 {
		t.Fatalf("one build for one new base: %v", h.cmds.calls)
	}
}

func TestBuildIgnoresTheWindowButTheRedeployWaits(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.Window = "02:00-03:00" })
	h.appProject()
	h.startup()
	h.run(2 * time.Minute)
	h.publish("node:26", "b")
	h.run(15 * time.Minute)
	if h.cmds.count("build") != 1 || h.cmds.count("up") != 0 {
		t.Fatalf("build now, redeploy in the window: %v", h.cmds.calls)
	}
	if p := h.state().Projects["app"]; p.Waiting != "window" || len(p.Outdated) != 1 || p.Outdated[0] != appRef {
		t.Fatalf("project = %+v", p)
	}
	h.run(15 * time.Hour)
	if h.cmds.count("build") != 1 || h.cmds.count("up") != 1 {
		t.Fatalf("the built image is deployed in the window, without another build: %v", h.cmds.calls)
	}
}

func TestFailedBuildBacksOffAndLeavesTheContainers(t *testing.T) {
	h := newHarness(t, nil)
	h.appProject()
	h.cmds.fail["build"] = 1
	h.startup()
	h.run(2 * time.Minute)
	h.publish("node:26", "b")
	h.run(12 * time.Minute)
	p := h.state().Projects["app"]
	if h.cmds.count("build") != 1 || h.cmds.count("up") != 0 || p.Phase != state.PhaseFailed || p.Failures != 1 || !strings.Contains(p.BuildError, "failed to solve") {
		t.Fatalf("calls %v, project %+v", h.cmds.calls, p)
	}
	if running := h.fd.runningImages("app", "web"); len(running) != 1 || running[0] != "sha256:app-1" {
		t.Fatalf("a failed build changes nothing: %v", running)
	}
	h.run(25 * time.Minute)
	if h.cmds.count("build") != 1 {
		t.Fatalf("no retry during the backoff: %v", h.cmds.calls)
	}
	h.run(10 * time.Minute)
	p = h.state().Projects["app"]
	if h.cmds.count("build") != 2 || h.cmds.count("up") != 1 || p.Phase != state.PhaseIdle || p.Failures != 0 || p.BuildError != "" {
		t.Fatalf("calls %v, project %+v", h.cmds.calls, p)
	}
}

func TestImageRebuiltByHandStartsANewRecord(t *testing.T) {
	h := newHarness(t, nil)
	h.appProject()
	h.startup()
	h.run(2 * time.Minute)
	h.publish("node:26", "b")
	h.run(2 * time.Minute)
	id := h.fd.build("app", "web") // docker compose up --build by hand
	if err := h.fd.composeUp("app", []string{"web"}); err != nil {
		t.Fatal(err)
	}
	h.run(30 * time.Minute)
	if n := h.cmds.count("build") + h.cmds.count("up"); n != 0 {
		t.Fatalf("the hand-built image already has the new base: %v", h.cmds.calls)
	}
	if rec := h.state().Projects["app"].Builds["web"]; rec.ImageID != id || rec.Bases["docker.io/library/node:26"] != dg("b") {
		t.Fatalf("record = %+v", rec)
	}
}

// Under the containerd image store an identical rebuild gets a new image ID
// (a new index) around the same platform manifest, the old image is deleted
// although a container runs it, and compose doesn't recreate the container.
func TestIdenticalRebuildUnderContainerd(t *testing.T) {
	h := newHarness(t, nil)
	h.appProject()
	h.fd.containerd, h.fd.sameBuilds = true, true
	h.fd.images["sha256:app-1"].content = "sha256:app-manifest"
	for _, c := range h.fd.containers {
		c.content = "sha256:app-manifest"
	}
	h.seed("nginx:1.31", "a")
	h.publish("nginx:1.31", "a")
	h.fd.addService("app", "proxy", "nginx:1.31", imageID("a"), true, nil)
	h.startup()
	h.run(2 * time.Minute)

	h.publish("node:26", "b")
	h.run(15 * time.Minute)
	if h.cmds.count("build") != 1 || h.cmds.count("up") != 0 {
		t.Fatalf("the same image needs no redeploy: %v", h.cmds.calls)
	}
	if !strings.Contains(h.logs.String(), "the image is the same") {
		t.Fatalf("log:\n%s", h.logs.String())
	}
	if rec := h.state().Projects["app"].Builds["web"]; rec.ImageID != "sha256:app-manifest" || rec.Bases["docker.io/library/node:26"] != dg("b") {
		t.Fatalf("record = %+v", rec)
	}

	// a redeploy for proxy also runs up for web: compose leaves web as is,
	// on the old index, and that must verify
	h.publish("nginx:1.31", "c")
	h.run(15 * time.Minute)
	p := h.state().Projects["app"]
	if h.cmds.count("up") != 1 || p.LastResult != state.ResultSuccess || p.Phase != state.PhaseIdle {
		t.Fatalf("calls %v, project %+v", h.cmds.calls, p)
	}
	if running := h.fd.runningImages("app", "web"); len(running) != 1 || running[0] != "sha256:app-1" {
		t.Fatalf("web was recreated: %v", running)
	}
	if _, ok := p.PreviousImages[appRef]; ok || slices.Contains(h.fd.removed, "sha256:app-1") {
		t.Fatalf("nothing of web was replaced: previous %v, removed %v", p.PreviousImages, h.fd.removed)
	}
	h.run(30 * time.Minute)
	if h.cmds.count("build") != 1 || h.cmds.count("up") != 1 {
		t.Fatalf("no loop: %v", h.cmds.calls)
	}
}

func TestRebuildUnderContainerd(t *testing.T) {
	h := newHarness(t, nil)
	h.appProject()
	h.fd.containerd = true
	h.fd.images["sha256:app-1"].content = "sha256:app-manifest"
	for _, c := range h.fd.containers {
		c.content = "sha256:app-manifest"
	}
	h.startup()
	h.run(2 * time.Minute)
	h.publish("node:26", "b")
	h.run(15 * time.Minute)
	running := h.fd.runningImages("app", "web")
	p := h.state().Projects["app"]
	if h.cmds.count("build") != 1 || h.cmds.count("up") != 1 || len(running) != 1 || running[0] == "sha256:app-1" || p.LastResult != state.ResultSuccess {
		t.Fatalf("calls %v, running %v, project %+v", h.cmds.calls, running, p)
	}
	if rec := p.Builds["web"]; rec.ImageID != h.fd.images[running[0]].content || rec.Bases["docker.io/library/node:26"] != dg("b") {
		t.Fatalf("record = %+v", rec)
	}
	if prev, ok := p.PreviousImages[appRef]; ok {
		t.Fatalf("the old image is gone, there is nothing to roll back to: %s", prev)
	}
	h.run(30 * time.Minute)
	if h.cmds.count("build") != 1 || h.cmds.count("up") != 1 {
		t.Fatalf("no loop: %v", h.cmds.calls)
	}
}

func TestShutdownStopsABuild(t *testing.T) {
	h := newHarness(t, nil)
	h.appProject()
	h.cmds.buildGate = make(chan struct{})
	h.startup()
	h.run(2 * time.Minute)
	h.publish("node:26", "b")
	ctx, cancel := context.WithCancel(context.Background())
	for i := 0; i < 15 && h.d.builder.Building() == ""; i++ {
		h.clk.advance(time.Minute)
		h.d.Cycle(ctx)
	}
	if h.d.builder.Building() != "app" || h.state().Projects["app"].BuildStarted.IsZero() {
		t.Fatalf("the build should be running: %v", h.cmds.calls)
	}
	h.clk.advance(time.Minute)
	h.d.Cycle(ctx)
	if h.cmds.count("build") != 1 || h.cmds.count("up") != 0 {
		t.Fatalf("no second build and no redeploy during a build: %v", h.cmds.calls)
	}
	cancel()
	h.d.builder.Wait()
	p := h.state().Projects["app"]
	if !p.BuildStarted.IsZero() || p.Failures != 0 || p.Phase == state.PhaseFailed {
		t.Fatalf("a stopped build is not a failure: %+v", p)
	}
	if !strings.Contains(h.logs.String(), "build interrupted") {
		t.Fatalf("log:\n%s", h.logs.String())
	}
}

func TestResolverRebuildServices(t *testing.T) {
	fd := newFakeDocker()
	fd.addImage("sha256:nginxA", "docker.io/library/nginx:1.31", "nginx@"+digestA)
	for _, name := range []string{"web", "api", "worker", "tool", "remote"} {
		fd.addImage("sha256:"+name, "x-"+name)
	}
	fd.addImage("sha256:web", "x-web", "x-web@"+digestB) // the containerd image store gives built images a digest too
	label := func(v string) map[string]string { return map[string]string{compose.LabelRebuild: v} }
	fd.addService("x", "web", "x-web", "sha256:web", true, label("node:26, ghcr.io/me/base:1"))
	fd.addService("x", "api", "x-api", "sha256:api", true, label("true"))
	fd.addService("x", "worker", "x-worker", "sha256:worker", true, nil)
	fd.addService("x", "tool", "x-tool", "sha256:tool", true, label("true"))
	fd.addService("x", "remote", "x-remote", "sha256:remote", true, label("true"))
	fd.addService("x", "proxy", "nginx:1.31", "sha256:nginxA", true, label("true"))
	cmds := &fakeCommands{fd: fd, fail: map[string]int{}, builds: map[string]map[string]*compose.BuildSpec{"x": {
		"web":    {Context: "/srv/x", Inline: "FROM ${BASE}\n"},
		"api":    {Context: "/srv/x", Inline: "FROM python:latest\nFROM node:26@" + digestA + "\n"},
		"worker": {Context: "/srv/x", Inline: "FROM node:26\n"},
		"remote": {Context: "https://github.com/me/remote.git"},
	}}}
	projects, err := NewInventory(fd).Projects(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	w, err := NewResolver(config.Default(), fd, NewBuildInspector(cmds)).Resolve(context.Background(), projects)
	if err != nil {
		t.Fatal(err)
	}
	mp := w.Project("x")
	if len(mp.Built) != 1 || mp.Built[0].Service != "web" || len(mp.Built[0].Bases) != 2 || mp.Built[0].Bases[1].String() != "ghcr.io/me/base:1" || mp.Built[0].TagID != "sha256:web" {
		t.Fatalf("built = %+v", mp.Built)
	}
	if len(mp.Tracked) != 1 || mp.Tracked[0].Service != "proxy" {
		t.Fatalf("an image from a registry is pulled, not rebuilt: %+v", mp.Tracked)
	}
	want := map[string]string{
		"api":    `no base image to watch: python:latest (matches exclude_images pattern "*:latest"), node:26@` + digestA + " (pinned by digest)",
		"worker": "refresher.rebuild=true rebuilds it",
		"tool":   "no build section",
		"remote": "can't tell its base images (the build context https://github.com/me/remote.git is remote)",
	}
	got := reasons(mp)
	for svc, w := range want {
		if !strings.Contains(got[svc], w) {
			t.Errorf("%s: reason %q, want %q", svc, got[svc], w)
		}
	}
	if cmds.count("config") != 1 {
		t.Fatalf("one docker compose config per project: %v", cmds.calls)
	}
}
