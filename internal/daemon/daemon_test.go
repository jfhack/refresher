package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jfhack/refresher/internal/compose"
	"github.com/jfhack/refresher/internal/config"
	"github.com/jfhack/refresher/internal/registry"
	"github.com/jfhack/refresher/internal/state"
)

const testHost = "unix:///var/run/docker.sock"

func dg(c string) string      { return "sha256:" + strings.Repeat(c, 64) }
func imageID(c string) string { return "sha256:id-" + c }

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type fakeRegistry struct {
	mu      sync.Mutex
	digests map[string]string
	err     error
	checks  int
}

func (r *fakeRegistry) Digest(_ context.Context, ref registry.Reference) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.checks++
	if r.err != nil {
		return "", r.err
	}
	d, ok := r.digests[ref.String()]
	if !ok {
		return "", &registry.StatusError{Code: 404, URL: ref.String()}
	}
	return d, nil
}

type fakeCommands struct {
	mu           sync.Mutex
	fd           *fakeDocker
	reg          *fakeRegistry
	calls        []string
	fail         map[string]int
	preflightErr error
	afterDown    func()
	builds       map[string]map[string]*compose.BuildSpec // project → service → build section
	buildGate    chan struct{}                            // non-nil: a build waits for it
}

func (c *fakeCommands) record(s string) {
	c.mu.Lock()
	c.calls = append(c.calls, s)
	c.mu.Unlock()
}

func (c *fakeCommands) shouldFail(kind string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fail[kind] > 0 {
		c.fail[kind]--
		return true
	}
	return false
}

func (c *fakeCommands) Run(ctx context.Context, argv []string, _ compose.RunOptions) (compose.Result, error) {
	switch argv[1] {
	case "pull":
		c.record("pull " + argv[2])
		if c.shouldFail("pull") {
			return compose.Result{}, &compose.ExitError{Code: 1, Stderr: "pull access denied"}
		}
		ref := registry.MustParseReference(argv[2])
		c.reg.mu.Lock()
		d := c.reg.digests[ref.String()]
		c.reg.mu.Unlock()
		c.fd.addImage(imageID(d[7:8]), ref.String(), ref.Name()+"@"+d)
		return compose.Result{}, nil
	case "context":
		return compose.Result{Stdout: testHost + "\n"}, nil
	case "compose":
		project, sub, rest := parseComposeArgv(argv)
		switch sub {
		case "version":
			return compose.Result{Stdout: "Docker Compose version v5.8.1\n"}, nil
		case "up":
			c.record("up " + project + " " + strings.Join(rest[1:], ","))
			if c.shouldFail("up") {
				return compose.Result{}, &compose.ExitError{Code: 1, Stderr: "port is already allocated"}
			}
			return compose.Result{}, c.fd.composeUp(project, rest[1:])
		case "down":
			c.record("down " + project + " " + strings.Join(rest, ","))
			c.fd.composeDown(project, rest)
			if c.afterDown != nil {
				c.afterDown()
			}
			return compose.Result{}, nil
		case "config":
			c.record("config " + project)
			services := map[string]any{}
			for name, spec := range c.builds[project] {
				services[name] = map[string]any{"build": spec}
			}
			out, err := json.Marshal(map[string]any{"name": project, "services": services})
			return compose.Result{Stdout: string(out)}, err
		case "build":
			c.record("build " + project + " " + strings.Join(rest[1:], ","))
			if c.buildGate != nil {
				select {
				case <-c.buildGate:
				case <-ctx.Done():
					return compose.Result{}, fmt.Errorf("docker interrupted: %w", ctx.Err())
				}
			}
			if c.shouldFail("build") {
				return compose.Result{}, &compose.ExitError{Code: 1, Stderr: "failed to solve: process did not complete successfully"}
			}
			for _, svc := range rest[1:] {
				c.fd.build(project, svc)
			}
			return compose.Result{}, nil
		}
	}
	return compose.Result{}, errors.New("fake docker: unexpected command " + strings.Join(argv, " "))
}

func (c *fakeCommands) Preflight(_ context.Context, p compose.Plan, _ time.Duration) ([]string, error) {
	c.record("preflight " + p.Project)
	return nil, c.preflightErr
}

func (c *fakeCommands) count(prefix string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, s := range c.calls {
		if strings.HasPrefix(s, prefix) {
			n++
		}
	}
	return n
}

func parseComposeArgv(argv []string) (project, sub string, rest []string) {
	for i := 2; i < len(argv); i++ {
		switch argv[i] {
		case "--project-name":
			project = argv[i+1]
			i++
		case "--project-directory", "-f", "--env-file":
			i++
		default:
			return project, argv[i], argv[i+1:]
		}
	}
	return project, "", nil
}

type harness struct {
	t     *testing.T
	fd    *fakeDocker
	reg   *fakeRegistry
	cmds  *fakeCommands
	clk   *fakeClock
	cfg   *config.Config
	store *state.Store
	d     *Daemon
	logs  *bytes.Buffer
}

func newHarness(t *testing.T, mutate func(*config.Config)) *harness {
	t.Helper()
	t.Setenv("DOCKER_HOST", "")
	os.Unsetenv("DOCKER_HOST")
	h := &harness{t: t, fd: newFakeDocker(), reg: &fakeRegistry{digests: map[string]string{}}, logs: &bytes.Buffer{},
		clk: &fakeClock{t: time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)}}
	h.cmds = &fakeCommands{fd: h.fd, reg: h.reg, fail: map[string]int{}}
	h.cfg = config.Default()
	h.cfg.CheckInterval = config.NewDuration(30 * time.Second) // jittered < 1 min: checked every cycle
	h.cfg.Stable = config.NewDuration(10 * time.Minute)
	h.cfg.VerifyTimeout = config.NewDuration(50 * time.Millisecond)
	if mutate != nil {
		mutate(h.cfg)
	}
	if err := h.cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var err error
	if h.store, err = state.NewStore(t.TempDir(), log); err != nil {
		t.Fatal(err)
	}
	h.d = New(Options{Config: h.cfg, Logger: log, API: h.fd, Commands: h.cmds, Store: h.store, Registry: h.reg,
		Clock: h.clk, DockerHost: testHost, Rand: rand.New(rand.NewPCG(1, 2))})
	h.d.redeployer.pollEvery = time.Millisecond
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("daemon log:\n%s\ncommands: %v", h.logs.String(), h.cmds.calls)
		}
	})
	return h
}

func (h *harness) publish(ref, c string) {
	h.reg.mu.Lock()
	h.reg.digests[registry.MustParseReference(ref).String()] = dg(c)
	h.reg.mu.Unlock()
}

func (h *harness) seed(ref, c string) {
	r := registry.MustParseReference(ref)
	h.fd.addImage(imageID(c), r.String(), r.Name()+"@"+dg(c))
}

func (h *harness) startup() {
	h.t.Helper()
	if err := h.d.Startup(context.Background()); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) run(d time.Duration) {
	for end := h.clk.Now().Add(d); h.clk.Now().Before(end); {
		h.clk.advance(time.Minute)
		h.d.Cycle(context.Background())
		h.d.builder.Wait()
	}
}

func (h *harness) state() *state.State {
	st, err := h.store.Read()
	if err != nil {
		h.t.Fatal(err)
	}
	return st
}

func (h *harness) webProject() {
	h.seed("nginx:1.31", "a")
	h.publish("nginx:1.31", "a")
	h.fd.addImage("sha256:pg", "docker.io/library/postgres:16@"+dg("e"), "postgres@"+dg("e"))
	h.fd.addService("web", "proxy", "nginx:1.31", imageID("a"), true, nil)
	h.fd.addService("web", "db", "postgres:16@"+dg("e"), "sha256:pg", true, nil)
	h.fd.addService("web", "worker", "nginx:1.31", imageID("a"), false, nil)
}

func TestQuickRetagsCauseOneRedeploy(t *testing.T) {
	h := newHarness(t, nil)
	h.webProject()
	h.startup()
	h.run(5 * time.Minute)
	if n := h.cmds.count("pull") + h.cmds.count("up"); n != 0 {
		t.Fatalf("nothing should happen while up to date, got %v", h.cmds.calls)
	}
	h.publish("nginx:1.31", "b")
	h.run(3 * time.Minute)
	h.publish("nginx:1.31", "c")
	h.run(3 * time.Minute)
	h.publish("nginx:1.31", "d")
	h.run(9 * time.Minute)
	if n := h.cmds.count("pull") + h.cmds.count("up"); n != 0 {
		t.Fatalf("nothing may happen before stable: %v", h.cmds.calls)
	}
	h.run(5 * time.Minute)

	if h.cmds.count("pull") != 1 || h.cmds.count("up") != 1 {
		t.Fatalf("want exactly one pull and one up, got %v", h.cmds.calls)
	}
	if !slices.Contains(h.cmds.calls, "up web db,proxy") {
		t.Errorf("up must name exactly the running services: %v", h.cmds.calls)
	}
	if got := h.fd.runningImages("web", "proxy"); !slices.Equal(got, []string{imageID("d")}) {
		t.Errorf("proxy runs %v, want %s", got, imageID("d"))
	}
	if got := h.fd.runningImages("web", "worker"); len(got) != 0 || h.fd.containerCount("web", "worker") != 1 {
		t.Errorf("the stopped worker must stay stopped (and keep its container)")
	}
	p := h.state().Projects["web"]
	if p.Phase != state.PhaseIdle || p.LastResult != state.ResultSuccess || p.Plan != nil {
		t.Errorf("project state after success = %+v", p)
	}
	if p.PreviousImages["docker.io/library/nginx:1.31"] != imageID("a") {
		t.Errorf("previous image = %v, want %s", p.PreviousImages, imageID("a"))
	}
	h.run(30 * time.Minute)
	if h.cmds.count("up") != 1 {
		t.Errorf("redeployed again: %v", h.cmds.calls)
	}
}

func TestUnusedImageIsNotCheckedAndForgotten(t *testing.T) {
	h := newHarness(t, nil)
	h.webProject()
	h.startup()
	h.run(2 * time.Minute)
	ref := "docker.io/library/nginx:1.31"
	if img := h.state().Images[ref]; img == nil || !slices.Equal(img.Projects, []string{"web"}) {
		t.Fatalf("image = %+v, want used by web", img)
	}

	h.fd.composeDown("web", []string{"proxy"})
	h.run(time.Minute)
	checks := h.reg.checks
	h.run(10 * time.Minute)
	if h.reg.checks != checks {
		t.Errorf("an unused image was checked %d more times", h.reg.checks-checks)
	}
	if img := h.state().Images[ref]; img == nil || len(img.Projects) != 0 {
		t.Fatalf("image = %+v, want kept with no projects", img)
	}

	h.clk.advance(25 * time.Hour)
	h.d.Cycle(context.Background())
	if _, ok := h.state().Images[ref]; ok {
		t.Error("an image unused for a day must be forgotten")
	}
}

func TestResetMakesTheDaemonCheckAgainNow(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.CheckInterval = config.NewDuration(time.Hour) })
	h.webProject()
	h.startup()
	h.run(2 * time.Minute)
	if h.reg.checks != 1 {
		t.Fatalf("checks = %d, want 1", h.reg.checks)
	}
	if _, err := h.store.Update(func(st *state.State) error { st.Reset(h.clk.Now()); return nil }); err != nil {
		t.Fatal(err)
	}
	h.run(time.Minute)
	if h.reg.checks != 2 {
		t.Errorf("checks = %d after a reset, want 2 (checked on the next cycle)", h.reg.checks)
	}
	if img := h.state().Images["docker.io/library/nginx:1.31"]; img == nil || !img.Known() || !slices.Equal(img.Projects, []string{"web"}) {
		t.Errorf("image after reset = %+v", img)
	}
	h.run(5 * time.Minute)
	if h.reg.checks != 2 {
		t.Errorf("checks = %d: checked again before check_interval", h.reg.checks)
	}
}

func TestCycleReturnsWhenWorkIsDue(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.CheckInterval = config.NewDuration(time.Hour) })
	h.webProject()
	h.startup()
	start := h.clk.Now()
	wake := h.d.Cycle(context.Background())
	if d := wake.Sub(start); d < 54*time.Minute || d > 66*time.Minute {
		t.Fatalf("idle: wake in %v, want the next check (1h ±10%%)", d)
	}

	h.publish("nginx:1.31", "b")
	for k := range h.d.nextCheck {
		h.d.nextCheck[k] = time.Time{}
	}
	h.clk.advance(time.Minute)
	seen := h.clk.Now()
	if wake = h.d.Cycle(context.Background()); !wake.Equal(seen.Add(10 * time.Minute)) {
		t.Fatalf("new digest: wake at %v, want when it is stable (%v)", wake, seen.Add(10*time.Minute))
	}
	h.clk.advance(wake.Sub(h.clk.Now()))
	if wake = h.d.Cycle(context.Background()); !wake.Equal(h.clk.Now()) {
		t.Errorf("after a redeploy: wake at %v, want now", wake)
	}
	if h.cmds.count("pull") != 1 || h.cmds.count("up") != 1 {
		t.Fatalf("want the pull and redeploy exactly when stable: %v", h.cmds.calls)
	}
}

func TestRegistryErrorsTriggerNothing(t *testing.T) {
	h := newHarness(t, nil)
	h.webProject()
	h.startup()
	h.run(2 * time.Minute)
	before := h.state().Images["docker.io/library/nginx:1.31"]
	for _, err := range []error{
		&registry.StatusError{Code: 429}, &registry.StatusError{Code: 503}, &registry.StatusError{Code: 401},
		&registry.StatusError{Code: 404}, context.DeadlineExceeded,
	} {
		h.reg.mu.Lock()
		h.reg.err = err
		h.reg.mu.Unlock()
		h.d.nextCheck = map[string]time.Time{} // force a check despite backoff
		h.run(2 * time.Minute)
	}
	if n := h.cmds.count("pull") + h.cmds.count("up"); n != 0 {
		t.Fatalf("registry errors must not trigger anything: %v", h.cmds.calls)
	}
	img := h.state().Images["docker.io/library/nginx:1.31"]
	if img.RemoteDigest != before.RemoteDigest || !img.ChangedAt.Equal(before.ChangedAt) {
		t.Errorf("errors changed the debounce state: %+v -> %+v", before, img)
	}
	if img.Failures == 0 || img.BackoffUntil.IsZero() || img.LastError == "" {
		t.Errorf("errors must back off: %+v", img)
	}
	h.reg.mu.Lock()
	checks := h.reg.checks
	h.reg.mu.Unlock()
	h.run(20 * time.Minute)
	h.reg.mu.Lock()
	defer h.reg.mu.Unlock()
	if h.reg.checks != checks {
		t.Errorf("checked during backoff: %d -> %d", checks, h.reg.checks)
	}
}

func TestPulledButNeverDeployedImageIsRemoved(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.Window = "03:00-04:00" })
	h.webProject()
	h.startup()
	h.run(time.Minute)
	h.publish("nginx:1.31", "b")
	h.run(12 * time.Minute)
	if h.cmds.count("pull") != 1 || h.cmds.count("up") != 0 {
		t.Fatalf("want one pull and no redeploy: %v", h.cmds.calls)
	}
	if st := h.state().Projects["web"]; st.Phase != state.PhasePending || st.Waiting != "window" || st.NextWindow.IsZero() {
		t.Errorf("status = %+v", st)
	}
	h.publish("nginx:1.31", "c")
	h.run(12 * time.Minute)
	if h.cmds.count("pull") != 2 {
		t.Fatalf("want a second pull: %v", h.cmds.calls)
	}
	if !slices.Contains(h.fd.removed, imageID("b")) {
		t.Errorf("image b (pulled, never deployed) must be removed; removed = %v", h.fd.removed)
	}
	if slices.Contains(h.fd.removed, imageID("a")) {
		t.Error("image a is still running and must not be removed")
	}
}

func TestPreviousImageRotation(t *testing.T) {
	h := newHarness(t, nil)
	h.seed("nginx:1.31", "a")
	h.publish("nginx:1.31", "a")
	h.fd.addService("solo", "web", "nginx:1.31", imageID("a"), true, nil)
	h.startup()
	h.run(time.Minute)
	for _, next := range []string{"b", "c"} {
		h.publish("nginx:1.31", next)
		h.run(12 * time.Minute)
	}
	p := h.state().Projects["solo"]
	if p.PreviousImages["docker.io/library/nginx:1.31"] != imageID("b") {
		t.Errorf("previous image = %v, want b", p.PreviousImages)
	}
	if !slices.Contains(h.fd.removed, imageID("a")) {
		t.Errorf("the older previous image (a) must be removed; removed = %v", h.fd.removed)
	}
	if slices.Contains(h.fd.removed, imageID("b")) {
		t.Errorf("the previous image (b) must be kept")
	}
}

func TestNoKeepPreviousImage(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.KeepPreviousImage = false })
	h.seed("nginx:1.31", "a")
	h.publish("nginx:1.31", "a")
	h.fd.addService("solo", "web", "nginx:1.31", imageID("a"), true, nil)
	h.startup()
	h.run(time.Minute)
	h.publish("nginx:1.31", "b")
	h.run(12 * time.Minute)
	if !slices.Contains(h.fd.removed, imageID("a")) {
		t.Errorf("replaced image must be removed right away; removed = %v", h.fd.removed)
	}
	if len(h.state().Projects["solo"].PreviousImages) != 0 {
		t.Error("no previous image may be recorded")
	}
}

func fullMode(c *config.Config) { c.Mode = "full" }

func TestFullModeRunsDownThenUp(t *testing.T) {
	h := newHarness(t, fullMode)
	h.webProject()
	h.startup()
	h.run(time.Minute)
	h.publish("nginx:1.31", "b")
	h.run(12 * time.Minute)
	var seq []string
	for _, c := range h.cmds.calls {
		if strings.HasPrefix(c, "down") || strings.HasPrefix(c, "up") {
			seq = append(seq, c)
		}
	}
	if !slices.Equal(seq, []string{"down web db,proxy", "up web db,proxy"}) {
		t.Fatalf("full mode commands = %v", seq)
	}
	if p := h.state().Projects["web"]; p.TakenDown || p.Phase != state.PhaseIdle {
		t.Errorf("state after full redeploy = %+v", p)
	}
}

func TestFullModeSurvivesCrashBetweenDownAndUp(t *testing.T) {
	h := newHarness(t, fullMode)
	h.webProject()
	h.startup()
	h.run(time.Minute)
	h.publish("nginx:1.31", "b")

	crashed := errors.New("crash")
	h.cmds.afterDown = func() { panic(crashed) }
	func() {
		defer func() {
			if r := recover(); r != crashed {
				panic(r)
			}
		}()
		h.run(12 * time.Minute)
		t.Fatal("expected the simulated crash")
	}()
	h.cmds.afterDown = nil
	if h.fd.containerCount("web", "proxy") != 0 {
		t.Fatal("setup: down should have removed proxy")
	}
	p := h.state().Projects["web"]
	if p.Phase != state.PhaseApplying || p.Plan == nil || !p.TakenDown || !slices.Equal(p.Plan.Services, []string{"db", "proxy"}) {
		t.Fatalf("state at crash = %+v", p)
	}

	h2 := newHarness(t, fullMode)
	h2.fd, h2.cmds.fd, h2.reg, h2.cmds.reg = h.fd, h.fd, h.reg, h.reg
	h2.store = h.store
	h2.d = New(Options{Config: h2.cfg, Logger: h.d.log, API: h.fd, Commands: h2.cmds, Store: h.store, Registry: h.reg,
		Clock: h.clk, DockerHost: testHost, Rand: rand.New(rand.NewPCG(3, 4))})
	h2.d.redeployer.pollEvery = time.Millisecond
	h2.startup()

	if !slices.Contains(h2.cmds.calls, "up web db,proxy") {
		t.Fatalf("restart must re-run up from the plan: %v", h2.cmds.calls)
	}
	if got := h.fd.runningImages("web", "proxy"); !slices.Equal(got, []string{imageID("b")}) {
		t.Errorf("proxy runs %v after recovery", got)
	}
	if p := h2.state().Projects["web"]; p.Phase != state.PhaseIdle || p.TakenDown || p.Plan != nil || p.PreviousImages["docker.io/library/nginx:1.31"] != imageID("a") {
		t.Errorf("state after recovery = %+v", p)
	}
}

func TestFailedUpIsRetriedFromPlanAfterBackoff(t *testing.T) {
	h := newHarness(t, fullMode)
	h.webProject()
	h.startup()
	h.run(time.Minute)
	h.publish("nginx:1.31", "b")
	h.cmds.fail["up"] = 1
	h.run(12 * time.Minute)
	p := h.state().Projects["web"]
	if p.Phase != state.PhaseFailed || !p.TakenDown || p.Plan == nil || !strings.Contains(p.LastError, "port is already allocated") {
		t.Fatalf("after failed up: %+v", p)
	}
	if delay := p.BackoffUntil.Sub(p.LastAttempt); delay != 30*time.Minute {
		t.Errorf("first backoff = %s, want 30m", delay)
	}
	ups := h.cmds.count("up")
	h.run(20 * time.Minute)
	if h.cmds.count("up") != ups {
		t.Fatal("retried during backoff")
	}
	h.run(15 * time.Minute)
	if h.cmds.count("up") != ups+1 {
		t.Fatalf("want one retry after backoff: %v", h.cmds.calls)
	}
	if p := h.state().Projects["web"]; p.Phase != state.PhaseIdle || p.TakenDown || p.Failures != 0 {
		t.Errorf("after retry: %+v", p)
	}
}

func TestPreflightFailureSkipsWithBackoff(t *testing.T) {
	h := newHarness(t, nil)
	h.webProject()
	h.startup()
	h.run(time.Minute)
	h.publish("nginx:1.31", "b")
	h.cmds.preflightErr = errors.New("env file: stat /srv/web/prod.env: no such file or directory")
	h.run(12 * time.Minute)
	p := h.state().Projects["web"]
	if p.Phase != state.PhaseFailed || p.LastResult != state.ResultSkipped || !strings.Contains(p.LastError, "prod.env") || p.TakenDown {
		t.Fatalf("after pre-flight failure: %+v", p)
	}
	if h.cmds.count("up")+h.cmds.count("down") != 0 {
		t.Fatalf("nothing may run after a failed pre-flight: %v", h.cmds.calls)
	}
	h.cmds.preflightErr = nil
	h.run(25 * time.Minute)
	if h.cmds.count("up") != 0 {
		t.Fatal("retried during backoff")
	}
	h.run(10 * time.Minute)
	if h.cmds.count("up") != 1 || h.state().Projects["web"].Phase != state.PhaseIdle {
		t.Errorf("want a successful retry after backoff: %v %+v", h.cmds.calls, h.state().Projects["web"])
	}
}

func TestUnhealthyAfterUpFailsVerification(t *testing.T) {
	h := newHarness(t, nil)
	h.seed("nginx:1.31", "a")
	h.publish("nginx:1.31", "a")
	h.fd.addService("solo", "web", "nginx:1.31", imageID("a"), true, nil)
	h.startup()
	h.run(time.Minute)
	h.publish("nginx:1.31", "b")
	h.run(10 * time.Minute)
	wrapped := &unhealthyAfterUp{fakeCommands: h.cmds}
	h.d.cmds = wrapped
	h.d.redeployer.cmds = wrapped
	h.run(3 * time.Minute)
	p := h.state().Projects["solo"]
	if p.Phase != state.PhaseFailed || !strings.Contains(p.LastError, "health is unhealthy") || p.Plan == nil {
		t.Fatalf("after unhealthy up: %+v", p)
	}
}

type unhealthyAfterUp struct{ *fakeCommands }

func (u *unhealthyAfterUp) Run(ctx context.Context, argv []string, o compose.RunOptions) (compose.Result, error) {
	res, err := u.fakeCommands.Run(ctx, argv, o)
	if _, sub, _ := parseComposeArgv(argv); sub == "up" {
		u.fd.mu.Lock()
		for _, c := range u.fd.containers {
			c.health = "unhealthy"
		}
		u.fd.mu.Unlock()
	}
	return res, err
}

func TestCorruptStateAtStartupStartsFresh(t *testing.T) {
	h := newHarness(t, nil)
	h.webProject()
	if err := os.WriteFile(h.store.Path(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.startup()
	h.run(time.Minute)
	img := h.state().Images["docker.io/library/nginx:1.31"]
	if img == nil || img.RemoteDigest != dg("a") || !img.ChangedAt.Equal(h.clk.Now()) {
		t.Errorf("timers must restart from now: %+v", img)
	}
	if !strings.Contains(h.logs.String(), "corrupt") {
		t.Error("the corrupt file must be logged")
	}
}

func TestDebounceTimerSurvivesRestart(t *testing.T) {
	h := newHarness(t, nil)
	h.webProject()
	h.startup()
	h.run(time.Minute)
	h.publish("nginx:1.31", "b")
	h.run(6 * time.Minute)
	changedAt := h.state().Images["docker.io/library/nginx:1.31"].ChangedAt

	d2 := New(Options{Config: h.cfg, Logger: h.d.log, API: h.fd, Commands: h.cmds, Store: h.store, Registry: h.reg,
		Clock: h.clk, DockerHost: testHost, Rand: rand.New(rand.NewPCG(5, 6))})
	d2.redeployer.pollEvery = time.Millisecond
	h.d = d2
	h.startup()
	h.run(3 * time.Minute)
	if h.cmds.count("up") != 0 {
		t.Fatal("restart must not reset or skip the debounce timer")
	}
	h.run(3 * time.Minute)
	if h.cmds.count("up") != 1 {
		t.Fatalf("want the redeploy right after the original stable time: %v", h.cmds.calls)
	}
	if got := h.state().Images["docker.io/library/nginx:1.31"].ChangedAt; !got.Equal(changedAt) {
		t.Errorf("changed_at moved across restart: %s -> %s", changedAt, got)
	}
}

func TestApplyLockHeldSkipsActions(t *testing.T) {
	h := newHarness(t, nil)
	h.webProject()
	h.startup()
	h.run(time.Minute)
	h.publish("nginx:1.31", "b")
	release, err := h.store.TryLockApply()
	if err != nil {
		t.Fatal(err)
	}
	h.run(15 * time.Minute)
	if h.cmds.count("pull")+h.cmds.count("up") != 0 {
		t.Fatalf("the daemon must not act while apply.lock is held: %v", h.cmds.calls)
	}
	release()
	h.run(time.Minute)
	if h.cmds.count("up") != 1 {
		t.Fatalf("after release the redeploy happens: %v", h.cmds.calls)
	}
}
