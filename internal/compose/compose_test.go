package compose

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func container(id, project, service string, created time.Time, running bool, extra map[string]string) Container {
	labels := map[string]string{
		LabelProject:     project,
		LabelService:     service,
		LabelWorkingDir:  "/srv/" + project,
		LabelConfigFiles: "/srv/" + project + "/compose.yml,/srv/" + project + "/compose.prod.yml",
		LabelOneoff:      "False",
	}
	for k, v := range extra {
		labels[k] = v
	}
	state := "exited"
	if running {
		state = "running"
	}
	return Container{ID: id, Name: project + "-" + service + "-1", Created: created, Running: running, State: state, ImageID: "sha256:" + id, ImageRef: "nginx:1.31", Labels: labels}
}

func TestGroupProjectsAndPlanArgv(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cs := []Container{
		container("a", "web", "proxy", t0, true, map[string]string{LabelEnvFiles: "/etc/web/prod.env,relative.env"}),
		container("b", "web", "app", t0.Add(time.Minute), true, map[string]string{LabelEnvFiles: "/etc/web/prod.env,relative.env"}),
		container("c", "web", "worker", t0, false, map[string]string{LabelEnvFiles: "/etc/web/prod.env,relative.env"}),
		container("d", "web", "app", t0.Add(-time.Hour), false, map[string]string{LabelOneoff: "True"}),
		{ID: "e", Labels: map[string]string{"other": "x"}, Running: true},
	}
	projects := GroupProjects(cs)
	if len(projects) != 1 {
		t.Fatalf("projects = %d, want 1", len(projects))
	}
	p := projects["web"]
	if p.WorkingDir != "/srv/web" || len(p.Warnings) != 0 {
		t.Errorf("project = %+v", p)
	}
	if !slices.Equal(p.EnvFiles, []string{"/etc/web/prod.env", "/srv/web/relative.env"}) {
		t.Errorf("env files = %v", p.EnvFiles)
	}
	if got := p.RunningServices(); !slices.Equal(got, []string{"app", "proxy"}) {
		t.Errorf("running services = %v (the stopped worker must not be named)", got)
	}
	if len(p.Service("app").Containers) != 1 {
		t.Errorf("one-off container must be ignored")
	}

	plan := p.Plan(ModeChanged)
	wantUp := "docker compose --project-name web --project-directory /srv/web -f /srv/web/compose.yml -f /srv/web/compose.prod.yml --env-file /etc/web/prod.env --env-file /srv/web/relative.env up -d app proxy"
	if got := strings.Join(plan.UpArgs(), " "); got != wantUp {
		t.Errorf("up argv:\n got %s\nwant %s", got, wantUp)
	}
	if steps := plan.Steps(); len(steps) != 1 {
		t.Errorf("changed mode steps = %d, want 1", len(steps))
	}
	full := p.Plan(ModeFull)
	steps := full.Steps()
	if len(steps) != 2 || strings.Join(steps[0][len(steps[0])-3:], " ") != "down app proxy" || steps[1][len(steps[1])-4] != "up" {
		t.Errorf("full steps = %v", steps)
	}
	for _, s := range steps {
		if slices.Contains(s, "-v") || slices.Contains(s, "--rmi") || slices.Contains(s, "--volumes") {
			t.Errorf("full mode must never remove volumes or images: %v", s)
		}
	}
	if got := strings.Join(plan.ConfigArgs(true)[len(plan.ConfigArgs(true))-2:], " "); got != "config --quiet" {
		t.Errorf("config args end = %q", got)
	}
}

func TestGroupProjectsWarnsOnLabelDrift(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	old := container("a", "web", "db", t0, true, nil)
	newer := container("b", "web", "app", t0.Add(time.Minute), true, nil)
	newer.Labels[LabelConfigFiles] = "/srv/web/compose.yml"
	p := GroupProjects([]Container{old, newer})["web"]
	if !slices.Equal(p.ConfigFiles, []string{"/srv/web/compose.yml"}) {
		t.Errorf("config files must come from the newest container, got %v", p.ConfigFiles)
	}
	if len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0], LabelConfigFiles) {
		t.Errorf("warnings = %v", p.Warnings)
	}
}

func TestPlanValidate(t *testing.T) {
	good := Plan{Project: "p", WorkingDir: "/srv/p", ConfigFiles: []string{"/srv/p/c.yml"}, Mode: ModeChanged, Services: []string{"a"}}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*Plan){
		"stdin":       func(p *Plan) { p.ConfigFiles = []string{"-"} },
		"no files":    func(p *Plan) { p.ConfigFiles = nil },
		"relative wd": func(p *Plan) { p.WorkingDir = "srv" },
		"no services": func(p *Plan) { p.Services = nil },
		"bad mode":    func(p *Plan) { p.Mode = "x" },
	} {
		p := good
		p.ConfigFiles = append([]string(nil), good.ConfigFiles...)
		mut(&p)
		if p.Validate() == nil {
			t.Errorf("%s: expected validation error", name)
		}
	}
}

func TestShellQuote(t *testing.T) {
	got := ShellQuote([]string{"docker", "compose", "-f", "/srv/my app/compose.yml", "it's", ""})
	want := `docker compose -f '/srv/my app/compose.yml' 'it'"'"'s' ''`
	if got != want {
		t.Errorf("ShellQuote = %s, want %s", got, want)
	}
}

func TestUnsetVariableWarnings(t *testing.T) {
	stderr := `time="2026-12-06T21:18:14Z" level=warning msg="The \"TAG\" variable is not set. Defaulting to a blank string."
time="2026-12-06T21:18:14Z" level=warning msg="something else"
`
	got := UnsetVariableWarnings(stderr)
	if len(got) != 1 || got[0] != `The "TAG" variable is not set. Defaulting to a blank string.` {
		t.Errorf("warnings = %q", got)
	}
}

func fakeDocker(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "docker")
	script := "#!/bin/sh\n" + body + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunnerRunsInDirAndCapturesOutput(t *testing.T) {
	dir := t.TempDir()
	r := NewRunner(nil).WithBinary(fakeDocker(t, `pwd; echo "args: $*"; echo oops >&2; exit 3`))
	res, err := r.Run(context.Background(), []string{"docker", "compose", "up", "-d", "a b"}, RunOptions{Dir: dir, Capture: true})
	var ee *ExitError
	if err == nil || !errors.As(err, &ee) || ee.Code != 3 || ee.Stderr != "oops" {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(res.Stdout, dir) || !strings.Contains(res.Stdout, "args: compose up -d a b") {
		t.Errorf("stdout = %q", res.Stdout)
	}
}

func TestRunnerTimeout(t *testing.T) {
	r := NewRunner(nil).WithBinary(fakeDocker(t, `sleep 5`))
	start := time.Now()
	_, err := r.Run(context.Background(), []string{"docker", "compose", "up"}, RunOptions{Timeout: 200 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 4*time.Second {
		t.Errorf("timeout did not stop the command quickly")
	}
}

func TestPreflight(t *testing.T) {
	dir := t.TempDir()
	cf := filepath.Join(dir, "compose.yml")
	ef := filepath.Join(dir, "prod.env")
	os.WriteFile(cf, []byte("services: {}\n"), 0o644)
	plan := Plan{Project: "p", WorkingDir: dir, ConfigFiles: []string{cf}, EnvFiles: []string{ef}, Mode: ModeChanged, Services: []string{"a"}}

	ok := NewRunner(nil).WithBinary(fakeDocker(t, `echo 'level=warning msg="The \"X\" variable is not set. Defaulting to a blank string."' >&2`))
	if _, err := ok.Preflight(context.Background(), plan, time.Minute); err == nil || !strings.Contains(err.Error(), "env file") {
		t.Fatalf("missing env file must fail pre-flight, got %v", err)
	}
	os.WriteFile(ef, []byte("X=1\n"), 0o644)
	warnings, err := ok.Preflight(context.Background(), plan, time.Minute)
	if err != nil || len(warnings) != 1 {
		t.Fatalf("preflight = %v, %v", warnings, err)
	}

	bad := NewRunner(nil).WithBinary(fakeDocker(t, `echo "required variable FOO is missing a value" >&2; exit 15`))
	if _, err := bad.Preflight(context.Background(), plan, time.Minute); err == nil || !strings.Contains(err.Error(), "FOO is missing") {
		t.Fatalf("compose config failure must fail pre-flight with its message, got %v", err)
	}
}
