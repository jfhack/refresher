//go:build integration

package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jfhack/refresher/internal/state"
)

const (
	stable   = 8 * time.Second
	retagGap = 2 * time.Second
)

const manifestTypes = "application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, " +
	"application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json"

func TestIntegration(t *testing.T) {
	e := setup(t)
	steps := []struct {
		name string
		fn   func()
	}{
		{"check prints the exact commands", e.checkCommands},
		{"quick re-tags cause one redeploy; the stopped service stays stopped", e.quickRetags},
		{"full mode recovers from a crash between down and up", e.fullModeCrash},
		{"registry errors trigger nothing", e.registryErrors},
		{"a new base image rebuilds a built service", e.rebuildOnNewBase},
	}
	for _, s := range steps {
		ok := t.Run(s.name, func(t *testing.T) {
			e.t = t
			defer func() { e.t = e.root }()
			s.fn()
		})
		if !ok {
			return
		}
	}
}

// Methods fail the current step (e.t); cleanups go on the root test.
type env struct {
	root, t    *testing.T
	dir        string
	bin        string
	realDocker string
	port       int
	registry   string
	repo       string
	ref        string
	project    string
	projDir    string
	files      []string
	envFile    string
	cfgPath    string
	stateDir   string
	ids        map[string]string
	digests    map[string]string
	daemons    []*daemon
}

func setup(t *testing.T) *env {
	e := &env{root: t, t: t, dir: t.TempDir(), ids: map[string]string{}, digests: map[string]string{}}
	var err error
	if e.realDocker, err = exec.LookPath("docker"); err != nil {
		t.Fatal("the docker CLI is required:", err)
	}
	e.cmd("docker", "info", "--format", "{{.ServerVersion}}")
	e.cmd("docker", "compose", "version")

	e.bin = filepath.Join(e.dir, "refresher")
	e.cmd("go", "build", "-o", e.bin, "../../cmd/refresher")
	e.cmd("go", "build", "-o", filepath.Join(e.dir, "image", "app"), "./testdata/app")
	write(t, filepath.Join(e.dir, "image", "Dockerfile"), "FROM scratch\nCOPY app version.txt /\nENTRYPOINT [\"/app\"]\nCMD [\"serve\"]\n")

	e.startRegistry()
	t.Cleanup(func() {
		out, _ := e.try("docker", "images", "--filter", "reference="+e.repo, "--format", "{{.ID}}")
		ids := append(strings.Fields(out), slices.Collect(maps.Values(e.ids))...)
		if len(ids) > 0 {
			e.try("docker", append([]string{"rmi", "-f"}, ids...)...)
		}
	})

	// v2...v5 are pushed under other tags and removed locally, so re-tagging 1.31
	// to one of them is a remote change refresher must pull.
	e.buildImage("v1", e.ref)
	for _, v := range []string{"v2", "v3", "v4", "v5"} {
		tag := e.repo + ":build-" + v
		e.buildImage(v, tag)
		e.cmd("docker", "rmi", tag)
	}

	e.cfgPath = filepath.Join(e.dir, "config.toml")
	e.stateDir = filepath.Join(e.dir, "state")
	e.writeConfig("")
	e.startProject()

	t.Cleanup(func() {
		for _, d := range e.daemons {
			d.kill()
			if t.Failed() {
				t.Logf("daemon log %s:\n%s", d.logPath, tail(d.logPath, 60))
			}
		}
	})
	return e
}

func (e *env) checkCommands() {
	out, err := e.refresher("check", e.project)
	if err != nil {
		e.t.Fatalf("check failed: %v\n%s", err, out)
	}
	for _, want := range []string{
		"  " + e.composeFlags() + " up -d db web",
		"Result: OK, " + e.project + " can be redeployed.",
	} {
		if !hasLine(out, want) {
			e.t.Errorf("check output lacks the line\n%s\n--- output:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "not running (stays stopped)") {
		e.t.Errorf("check should show the stopped worker as not tracked:\n%s", out)
	}
	if strings.Contains(out, " down") {
		e.t.Errorf("changed mode must not run down:\n%s", out)
	}
}

func (e *env) quickRetags() {
	d := e.startDaemon()
	d.waitFor(30*time.Second, "tracking image", "image", e.ref)
	before := e.containers()

	var last time.Time
	for i, v := range []string{"v2", "v3", "v4"} {
		if i > 0 {
			time.Sleep(retagGap)
		}
		e.retag(v)
		last = time.Now()
	}
	done := d.waitFor(stable+2*time.Minute, "redeploy succeeded", "project", e.project)
	time.Sleep(stable + 3*time.Second)
	d.stop()

	if n := d.count("new digest on the registry", "image", e.ref); n < 2 {
		e.t.Errorf("the daemon saw %d of the 3 re-tags; the test needs it to see them separately", n)
	}
	pulls := d.all("pulling", "image", e.ref)
	if len(pulls) != 1 || d.count("redeploy starting", "project", e.project) != 1 {
		e.t.Fatalf("want one pull and one redeploy, got %d pulls and %d redeploys", len(pulls), d.count("redeploy starting", "project", e.project))
	}
	if at := pulls[0].at(); at.Before(last.Add(stable - 200*time.Millisecond)) {
		e.t.Errorf("pulled at %s, before the last re-tag (%s) was stable for %s", at.Format(time.StampMilli), last.Format(time.StampMilli), stable)
	}
	if !strings.Contains(done.str("services"), "db,web") {
		e.t.Errorf("redeployed services = %q, want db,web", done.str("services"))
	}

	after := e.containers()
	e.wantRunning(after, "v4", "db", "web")
	for _, s := range []string{"db", "web"} {
		if after[s].ID == before[s].ID {
			e.t.Errorf("%s was not recreated", s)
		}
	}
	e.wantStoppedWorker(after, before)

	st := e.status()
	p := st.Projects[e.project]
	if p == nil || p.Phase != state.PhaseIdle || p.LastResult != state.ResultSuccess || p.Plan != nil {
		e.t.Errorf("project state = %+v", p)
	} else if p.PreviousImages[e.ref] != e.ids["v1"] {
		e.t.Errorf("previous image = %v, want %s", p.PreviousImages, e.ids["v1"])
	}
}

func (e *env) fullModeCrash() {
	e.writeConfig(fmt.Sprintf("\n[projects.%q]\nmode = \"full\"\n", e.project))
	out, err := e.refresher("check", e.project)
	if err != nil {
		e.t.Fatalf("check failed: %v\n%s", err, out)
	}
	for _, want := range []string{"  " + e.composeFlags() + " down db web", "  " + e.composeFlags() + " up -d db web"} {
		if !hasLine(out, want) {
			e.t.Fatalf("full-mode check output lacks the line\n%s\n--- output:\n%s", want, out)
		}
	}

	wrap := filepath.Join(e.dir, "wrap")
	mark := filepath.Join(e.dir, "crashed")
	write(e.t, filepath.Join(wrap, "docker"), `#!/bin/sh
"$REFRESHER_IT_REAL_DOCKER" "$@"
rc=$?
for a in "$@"; do
	if [ "$a" = down ] && [ ! -e "$REFRESHER_IT_CRASH_MARK" ]; then
		: >"$REFRESHER_IT_CRASH_MARK"
		kill -9 "$PPID"
	fi
done
exit "$rc"
`)
	if err := os.Chmod(filepath.Join(wrap, "docker"), 0o755); err != nil {
		e.t.Fatal(err)
	}
	before := e.containers()
	d := e.startDaemon("PATH="+wrap+":"+os.Getenv("PATH"), "REFRESHER_IT_REAL_DOCKER="+e.realDocker, "REFRESHER_IT_CRASH_MARK="+mark)
	d.waitFor(30*time.Second, "registry digest unchanged", "image", e.ref)
	e.retag("v5")
	if !d.exited(stable + 2*time.Minute) {
		e.t.Fatal("the daemon was not killed after compose down")
	}
	if _, err := os.Stat(mark); err != nil {
		e.t.Fatalf("the daemon exited without running down: %v", d.err)
	}

	down := e.containers()
	for _, s := range []string{"db", "web"} {
		if _, ok := down[s]; ok {
			e.t.Errorf("%s still has a container after down", s)
		}
	}
	e.wantStoppedWorker(down, before)
	p := e.status().Projects[e.project]
	if p == nil || p.Phase != state.PhaseApplying || !p.TakenDown || p.Plan == nil || !slices.Equal(p.Plan.Services, []string{"db", "web"}) {
		e.t.Fatalf("state after the crash = %+v", p)
	}

	d = e.startDaemon()
	d.waitFor(2*time.Minute, "redeploy succeeded", "project", e.project)
	d.stop()
	if d.count("finishing redeploy from the saved plan", "project", e.project) != 1 {
		e.t.Error("the restarted daemon did not finish the redeploy from the saved plan")
	}
	after := e.containers()
	e.wantRunning(after, "v5", "db", "web")
	e.wantStoppedWorker(after, before)
	p = e.status().Projects[e.project]
	if p == nil || p.Phase != state.PhaseIdle || p.LastResult != state.ResultSuccess || p.TakenDown {
		e.t.Errorf("state after recovery = %+v", p)
	}
}

func (e *env) registryErrors() {
	d := e.startDaemon()
	d.waitFor(30*time.Second, "registry digest unchanged", "image", e.ref)
	before := e.containers()

	e.cmd("docker", "stop", "-t", "1", e.registry)
	defer func() {
		e.cmd("docker", "start", e.registry)
		e.waitRegistry()
	}()
	d.waitFor(30*time.Second, "registry check failed; nothing changes, backing off", "image", e.ref)
	time.Sleep(stable + 2*time.Second)
	d.stop()

	if n := d.count("pulling", "image", e.ref) + d.count("redeploy starting", "project", e.project); n != 0 {
		e.t.Errorf("a registry error caused %d pulls/redeploys", n)
	}
	after := e.containers()
	for s, c := range before {
		if after[s].ID != c.ID || after[s].Running != c.Running {
			e.t.Errorf("%s changed: %+v → %+v", s, c, after[s])
		}
	}
	img := e.status().Images[e.ref]
	switch {
	case img == nil:
		e.t.Fatal("image state missing")
	case img.LastError == "" || !img.BackoffUntil.After(time.Now()):
		e.t.Errorf("the failure must be recorded with a backoff: %+v", img)
	case img.RemoteDigest != e.digests["v5"]:
		e.t.Errorf("remote digest = %s, want it unchanged (%s)", img.RemoteDigest, e.digests["v5"])
	}
}

func (e *env) startRegistry() {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		e.t.Fatal(err)
	}
	e.port = l.Addr().(*net.TCPAddr).Port
	l.Close()
	image := os.Getenv("REFRESHER_IT_REGISTRY_IMAGE")
	if image == "" {
		image = "registry:2"
	}
	if _, err := e.try("docker", "image", "inspect", image); err != nil {
		e.t.Logf("pulling %s (the only download these tests make)", image)
		e.cmd("docker", "pull", "-q", image)
	}
	e.registry = fmt.Sprintf("refresher-it-registry-%d", e.port)
	e.cmd("docker", "run", "-d", "--name", e.registry, "-p", fmt.Sprintf("127.0.0.1:%d:5000", e.port), image)
	e.root.Cleanup(func() { e.try("docker", "rm", "-f", "-v", e.registry) })
	e.waitRegistry()
	e.repo = fmt.Sprintf("localhost:%d/test", e.port)
	e.ref = e.repo + ":1.31"
}

func (e *env) waitRegistry() {
	eventually(e.t, 30*time.Second, "registry answering", func() bool {
		resp, err := http.Get(e.registryURL("/v2/"))
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
}

func (e *env) registryURL(path string) string {
	return fmt.Sprintf("http://127.0.0.1:%d%s", e.port, path)
}

func (e *env) buildImage(version, tag string) {
	write(e.t, filepath.Join(e.dir, "image", "version.txt"), version+" "+time.Now().Format(time.RFC3339Nano)+"\n")
	e.cmd("docker", "build", "-q", "-t", tag, filepath.Join(e.dir, "image"))
	e.cmd("docker", "push", "-q", tag)
	e.ids[version] = e.cmd("docker", "image", "inspect", "--format", "{{.Id}}", tag)
	_, _, e.digests[version] = e.manifest(tag[strings.LastIndex(tag, ":")+1:])
}

func (e *env) manifest(tag string) (body []byte, contentType, digest string) {
	req, _ := http.NewRequest(http.MethodGet, e.registryURL("/v2/test/manifests/"+tag), nil)
	req.Header.Set("Accept", manifestTypes)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("GET manifest %s: %s %s", tag, resp.Status, body)
	}
	return body, resp.Header.Get("Content-Type"), resp.Header.Get("Docker-Content-Digest")
}

func (e *env) retag(version string) {
	body, ct, _ := e.manifest("build-" + version)
	req, _ := http.NewRequest(http.MethodPut, e.registryURL("/v2/test/manifests/1.31"), bytes.NewReader(body))
	req.Header.Set("Content-Type", ct)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		e.t.Fatalf("PUT manifest 1.31: %s", resp.Status)
	}
}

func (e *env) startProject() {
	e.project = fmt.Sprintf("refresher-it-%d", e.port)
	e.projDir = filepath.Join(e.dir, "project")
	e.files = []string{filepath.Join(e.projDir, "compose.yml"), filepath.Join(e.projDir, "compose.prod.yml")}
	e.envFile = filepath.Join(e.projDir, "prod.env")
	write(e.t, e.files[0], `services:
  db:
    image: ${IMAGE:?set IMAGE in the env file}
    labels:
      refresher.enable: "true"
    healthcheck: &health
      test: ["CMD", "/app", "health"]
      interval: 1s
      timeout: 2s
      retries: 30
    stop_grace_period: 2s
  web:
    image: ${IMAGE:?set IMAGE in the env file}
    depends_on:
      db:
        condition: service_healthy
        restart: true
    healthcheck: *health
    stop_grace_period: 2s
  worker:
    image: ${IMAGE:?set IMAGE in the env file}
    stop_grace_period: 2s
`)
	write(e.t, e.files[1], `services:
  web:
    environment:
      GREETING: ${GREETING:?set GREETING in the env file}
`)
	write(e.t, e.envFile, "IMAGE="+e.ref+"\nGREETING=hello\n")
	e.root.Cleanup(func() { e.compose("down", "-t", "1", "--remove-orphans") })
	if out, err := e.compose("up", "-d", "--wait"); err != nil {
		e.t.Fatalf("compose up: %v\n%s", err, out)
	}
	if out, err := e.compose("stop", "worker"); err != nil {
		e.t.Fatalf("compose stop worker: %v\n%s", err, out)
	}
}

func (e *env) composeFlags() string {
	s := "docker compose --project-name " + e.project + " --project-directory " + e.projDir
	for _, f := range e.files {
		s += " -f " + f
	}
	return s + " --env-file " + e.envFile
}

func (e *env) compose(args ...string) (string, error) {
	argv := append(strings.Fields(e.composeFlags())[1:], args...)
	cmd := exec.Command(e.realDocker, argv...)
	cmd.Dir = e.projDir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (e *env) writeConfig(extra string) {
	write(e.t, e.cfgPath, fmt.Sprintf(`# integration test: manage only labeled projects (just ours)
select = "labeled"
check_interval = "1s"
stable = "%ds"
command_timeout = "3m"
verify_timeout = "90s"
log_level = "debug"
log_format = "json"
%s`, int(stable.Seconds()), extra))
}

type ctr struct {
	ID, Image, Health string
	Running           bool
}

func (e *env) containers() map[string]ctr {
	ids := strings.Fields(e.cmd("docker", "ps", "-aq", "--filter", "label=com.docker.compose.project="+e.project))
	out := map[string]ctr{}
	if len(ids) == 0 {
		return out
	}
	var raw []struct {
		ID    string `json:"Id"`
		Image string
		State struct {
			Running bool
			Health  *struct{ Status string }
		}
		Config struct{ Labels map[string]string }
	}
	if err := json.Unmarshal([]byte(e.cmd("docker", append([]string{"inspect"}, ids...)...)), &raw); err != nil {
		e.t.Fatal(err)
	}
	for _, r := range raw {
		c := ctr{ID: r.ID, Image: r.Image, Running: r.State.Running}
		if r.State.Health != nil {
			c.Health = r.State.Health.Status
		}
		out[r.Config.Labels["com.docker.compose.service"]] = c
	}
	return out
}

func (e *env) wantRunning(cs map[string]ctr, version string, services ...string) {
	e.t.Helper()
	for _, s := range services {
		c, ok := cs[s]
		switch {
		case !ok || !c.Running:
			e.t.Errorf("%s is not running: %+v", s, c)
		case c.Image != e.ids[version]:
			e.t.Errorf("%s runs %s, want %s (%s)", s, c.Image, version, e.ids[version])
		case c.Health != "healthy":
			e.t.Errorf("%s health = %q", s, c.Health)
		}
	}
}

func (e *env) wantStoppedWorker(now, before map[string]ctr) {
	e.t.Helper()
	w, ok := now["worker"]
	switch {
	case !ok:
		e.t.Error("the stopped worker's container is gone")
	case w.Running:
		e.t.Error("the stopped worker was started")
	case w.ID != before["worker"].ID || w.Image != e.ids["v1"]:
		e.t.Errorf("the stopped worker was recreated: %+v", w)
	}
}

func (e *env) status() *state.State {
	out, err := e.refresher("status", "--json")
	if err != nil {
		e.t.Fatalf("status --json: %v\n%s", err, out)
	}
	var v struct {
		State *state.State `json:"state"`
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil || v.State == nil {
		e.t.Fatalf("status --json: %v\n%s", err, out)
	}
	return v.State
}

func (e *env) refresher(args ...string) (string, error) {
	cmd := exec.Command(e.bin, append([]string{"--config", e.cfgPath, "--state-dir", e.stateDir}, args...)...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.String(), err
}

func (e *env) cmd(name string, args ...string) string {
	e.t.Helper()
	out, err := e.try(name, args...)
	if err != nil {
		e.t.Fatalf("%s %s: %v", name, strings.Join(args, " "), err)
	}
	return out
}

func (e *env) try(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

type daemon struct {
	t       func() *testing.T
	cmd     *exec.Cmd
	logPath string
	done    chan struct{}
	err     error
}

func (e *env) startDaemon(extraEnv ...string) *daemon {
	f, err := os.CreateTemp(e.dir, "daemon-*.log")
	if err != nil {
		e.t.Fatal(err)
	}
	cmd := exec.Command(e.bin, "--config", e.cfgPath, "--state-dir", e.stateDir, "daemon")
	cmd.Env = append(os.Environ(), extraEnv...)
	cmd.Stdout, cmd.Stderr = f, f
	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	d := &daemon{t: func() *testing.T { return e.t }, cmd: cmd, logPath: f.Name(), done: make(chan struct{})}
	go func() {
		d.err = cmd.Wait()
		f.Close()
		close(d.done)
	}()
	e.daemons = append(e.daemons, d)
	d.waitFor(time.Minute, "refresher started")
	return d
}

func (d *daemon) exited(timeout time.Duration) bool {
	select {
	case <-d.done:
		return true
	case <-time.After(timeout):
		return false
	}
}

func (d *daemon) stop() {
	t := d.t()
	t.Helper()
	_ = d.cmd.Process.Signal(syscall.SIGTERM)
	if !d.exited(time.Minute) {
		t.Fatal("the daemon did not stop within a minute of SIGTERM")
	}
	if d.err != nil {
		t.Errorf("daemon exit after SIGTERM: %v", d.err)
	}
	if d.count("refresher stopped") != 1 {
		t.Error("the daemon did not log a clean stop")
	}
}

func (d *daemon) kill() {
	select {
	case <-d.done:
	default:
		_ = d.cmd.Process.Kill()
		<-d.done
	}
}

type entry map[string]any

func (en entry) str(k string) string { s, _ := en[k].(string); return s }

func (en entry) at() time.Time {
	t, _ := time.Parse(time.RFC3339Nano, en.str("time"))
	return t
}

func (en entry) is(msg string, kv ...string) bool {
	if en.str("msg") != msg {
		return false
	}
	for i := 0; i+1 < len(kv); i += 2 {
		if en.str(kv[i]) != kv[i+1] {
			return false
		}
	}
	return true
}

func (d *daemon) all(msg string, kv ...string) []entry {
	data, _ := os.ReadFile(d.logPath)
	var out []entry
	for line := range strings.Lines(string(data)) {
		var en entry
		if json.Unmarshal([]byte(line), &en) == nil && en.is(msg, kv...) {
			out = append(out, en)
		}
	}
	return out
}

func (d *daemon) count(msg string, kv ...string) int { return len(d.all(msg, kv...)) }

func (d *daemon) waitFor(timeout time.Duration, msg string, kv ...string) entry {
	t := d.t()
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if es := d.all(msg, kv...); len(es) > 0 {
			return es[0]
		}
		select {
		case <-d.done:
			if es := d.all(msg, kv...); len(es) > 0 {
				return es[0]
			}
			t.Fatalf("the daemon exited (%v) before logging %q %v; log:\n%s", d.err, msg, kv, tail(d.logPath, 40))
		case <-time.After(200 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %q %v within %s; log:\n%s", msg, kv, timeout, tail(d.logPath, 40))
		}
	}
}

func eventually(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(timeout); !cond(); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func hasLine(out, want string) bool {
	for line := range strings.Lines(out) {
		if strings.TrimRight(line, "\n") == want {
			return true
		}
	}
	return false
}

func tail(path string, n int) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return err.Error()
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

// rebuildOnNewBase: a second project builds FROM the test image; re-tagging it rebuilds and redeploys.
func (e *env) rebuildOnNewBase() {
	project, dir := e.project+"-build", filepath.Join(e.dir, "build")
	write(e.t, filepath.Join(dir, "Dockerfile"), "ARG BASE\nFROM ${BASE}\nLABEL refresher.it=built\n")
	write(e.t, filepath.Join(dir, "compose.yml"), fmt.Sprintf(`services:
  app:
    build:
      context: .
      args:
        BASE: %s
    labels:
      refresher.rebuild: "true"
    healthcheck:
      test: ["CMD", "/app", "health"]
      interval: 1s
      timeout: 2s
      retries: 30
    stop_grace_period: 2s
`, e.ref))
	compose := func(args ...string) string {
		e.t.Helper()
		return e.cmd(e.realDocker, append([]string{"compose", "--project-name", project, "--project-directory", dir, "-f", filepath.Join(dir, "compose.yml")}, args...)...)
	}
	e.root.Cleanup(func() {
		e.try(e.realDocker, "compose", "--project-name", project, "--project-directory", dir, "-f", filepath.Join(dir, "compose.yml"), "down", "-t", "1", "--rmi", "local")
		if p := e.status().Projects[project]; p != nil && p.PreviousImages != nil {
			e.try("docker", append([]string{"rmi", "-f"}, slices.Collect(maps.Values(p.PreviousImages))...)...)
		}
	})
	compose("up", "-d", "--build", "--wait")
	if out, err := e.refresher("reset", "--yes"); err != nil { // the last step left the image in backoff
		e.t.Fatalf("reset: %v\n%s", err, out)
	}
	app := func() ctr {
		e.t.Helper()
		id := compose("ps", "-q", "app")
		return ctr{ID: id, Image: e.cmd("docker", "inspect", "--format", "{{.Image}}", id)}
	}
	// what the container runs: the platform image under the containerd image store, else the image ID
	runs := func(c ctr) string {
		e.t.Helper()
		return e.cmd("docker", "inspect", "--format", "{{if .ImageManifestDescriptor}}{{.ImageManifestDescriptor.Digest}}{{else}}{{.Image}}{{end}}", c.ID)
	}
	version := func(c ctr) string {
		e.t.Helper()
		return e.cmd("docker", "cp", c.ID+":/version.txt", "-")
	}
	before := app()
	if !strings.Contains(version(before), "v5 ") {
		e.t.Fatalf("the first build should use the v5 base: %q", version(before))
	}

	out, err := e.refresher("check", project)
	if err != nil {
		e.t.Fatalf("check failed: %v\n%s", err, out)
	}
	for _, want := range []string{"rebuilt on a new " + e.ref + " (from the Dockerfile)", " build --pull app  # first, when a base image changes"} {
		if !strings.Contains(out, want) {
			e.t.Errorf("check output lacks %q:\n%s", want, out)
		}
	}

	d := e.startDaemon()
	d.waitFor(30*time.Second, "rebuilt when a base image changes", "project", project, "service", "app")
	d.waitFor(30*time.Second, "registry digest unchanged", "image", e.ref)
	e.retag("v4")
	d.waitFor(stable+3*time.Minute, "redeploy succeeded", "project", project)
	d.stop()

	if n := d.count("build starting", "project", project); n != 1 {
		e.t.Errorf("%d builds, want 1", n)
	}
	after := app()
	if after.ID == before.ID || after.Image == before.Image {
		e.t.Fatalf("app was not rebuilt and recreated: %+v → %+v", before, after)
	}
	if v := version(after); !strings.Contains(v, "v4 ") {
		e.t.Errorf("the rebuilt image should have the v4 base: %q", v)
	}
	// the containerd image store deletes the old image when the build moves the tag
	previous := before.Image
	if _, err := e.try("docker", "image", "inspect", before.Image); err != nil {
		previous = ""
	}
	p := e.status().Projects[project]
	switch {
	case p == nil || p.Phase != state.PhaseIdle || p.LastResult != state.ResultSuccess:
		e.t.Errorf("project state = %+v", p)
	case p.Builds["app"] == nil || p.Builds["app"].ImageID != runs(after) || p.Builds["app"].Bases[e.ref] != e.digests["v4"]:
		e.t.Errorf("build record = %+v, want image %s from %s", p.Builds["app"], runs(after), e.digests["v4"])
	case p.PreviousImages["docker.io/library/"+project+"-app:latest"] != previous:
		e.t.Errorf("previous images = %v, want %q", p.PreviousImages, previous)
	}

	// the base is unchanged: the same image, under a new index with the containerd image store
	if out, err := e.refresher("apply", project, "--build"); err != nil || !strings.Contains(out, "build finished; the image is the same") || !strings.Contains(out, "redeploy succeeded") {
		e.t.Errorf("apply --build: %v\n%s", err, out)
	}
}
