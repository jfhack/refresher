package daemon

import (
	"context"
	"strings"
	"testing"

	"github.com/jfhack/refresher/internal/compose"
	"github.com/jfhack/refresher/internal/config"
)

const (
	digestA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	digestB = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func resolveWorld(t *testing.T, cfg *config.Config, fd *fakeDocker) *World {
	t.Helper()
	projects, err := NewInventory(fd).Projects(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	w, err := NewResolver(cfg, fd, nil).Resolve(context.Background(), projects)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func reasons(mp *ManagedProject) map[string]string {
	out := map[string]string{}
	for _, u := range mp.Untracked {
		out[u.Service] = u.Reason
	}
	return out
}

func TestResolverClassifiesServices(t *testing.T) {
	fd := newFakeDocker()
	fd.addImage("sha256:nginxA", "docker.io/library/nginx:1.31", "nginx@"+digestA)
	fd.addImage("sha256:pg", "docker.io/library/postgres:16", "postgres@"+digestB)
	fd.addImage("sha256:built", "docker.io/library/web-app:latest")
	fd.addImage("sha256:redis", "docker.io/library/redis:latest", "redis@"+digestA)
	fd.addImage("sha256:local", "docker.io/library/mytool:1")

	fd.addService("web", "proxy", "nginx:1.31", "sha256:nginxA", true, nil)
	fd.addService("web", "db", "postgres:16@"+digestB, "sha256:pg", true, nil)
	fd.addService("web", "app", "web-app", "sha256:built", true, nil)
	fd.addService("web", "cache", "redis", "sha256:redis", true, nil)
	fd.addService("web", "tool", "mytool:1", "sha256:local", true, nil)
	fd.addService("web", "admin", "nginx:1.31", "sha256:nginxA", true, map[string]string{compose.LabelEnable: "false"})
	fd.addService("web", "debug", "nginx:1.31", "sha256:nginxA", false, nil)

	w := resolveWorld(t, config.Default(), fd)
	mp := w.Project("web")
	if mp == nil || !mp.Eligible() {
		t.Fatalf("project not eligible: %+v", mp)
	}
	if len(mp.Tracked) != 1 || mp.Tracked[0].Service != "proxy" || mp.Tracked[0].Ref.String() != "docker.io/library/nginx:1.31" {
		t.Fatalf("tracked = %+v", mp.Tracked)
	}
	r := reasons(mp)
	want := map[string]string{
		"db":    "pinned by digest",
		"app":   "built locally (the label refresher.rebuild=true",
		"cache": "matches exclude_images",
		"tool":  "no registry digest",
		"admin": "refresher.enable=false",
		"debug": "not running",
	}
	for svc, frag := range want {
		if !strings.Contains(r[svc], frag) {
			t.Errorf("%s: reason %q, want it to mention %q", svc, r[svc], frag)
		}
	}
	if got := mp.Plan().Services; strings.Join(got, ",") != "admin,app,cache,db,proxy,tool" {
		t.Errorf("plan services = %v (stopped 'debug' must not be named)", got)
	}
	if img := w.Images["docker.io/library/nginx:1.31"]; img == nil || img.ID != "sha256:nginxA" || len(img.Digests) != 1 {
		t.Errorf("local image = %+v", img)
	}
}

func TestResolverSelectionAndLabels(t *testing.T) {
	fd := newFakeDocker()
	fd.addImage("sha256:n", "docker.io/library/nginx:1.31", "nginx@"+digestA)
	fd.addService("labeled", "a", "nginx:1.31", "sha256:n", true, map[string]string{compose.LabelEnable: "true", compose.LabelWindow: "03:00-05:00"})
	fd.addService("labeled", "b", "nginx:1.31", "sha256:n", true, map[string]string{compose.LabelWindow: "03:00-05:00"})
	fd.addService("plain", "a", "nginx:1.31", "sha256:n", true, nil)
	fd.addService("conflict", "a", "nginx:1.31", "sha256:n", true, map[string]string{compose.LabelMode: "full"})
	fd.addService("conflict", "b", "nginx:1.31", "sha256:n", true, map[string]string{compose.LabelMode: "changed"})
	fd.addService("badlabel", "a", "nginx:1.31", "sha256:n", true, map[string]string{compose.LabelWindow: "03:00"})
	fd.addService("excluded", "a", "nginx:1.31", "sha256:n", true, nil)

	cfg := config.Default()
	cfg.Select = config.SelectLabeled
	cfg.ExcludeProjects = []string{"excluded"}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	w := resolveWorld(t, cfg, fd)

	if p := w.Project("labeled"); !p.Eligible() || len(p.Tracked) != 2 || p.Settings.Window.String() != "03:00-05:00" || p.Settings.WindowFrom != "label" {
		t.Errorf("labeled: %+v", p)
	}
	if p := w.Project("plain"); p.Managed || !strings.Contains(p.Skip, "select") {
		t.Errorf("plain must not be selected: %+v", p)
	}

	cfg.Select = config.SelectAll
	_ = cfg.Validate()
	w = resolveWorld(t, cfg, fd)
	if p := w.Project("plain"); !p.Eligible() {
		t.Errorf("plain must be managed with select=all: %s", p.Skip)
	}
	if p := w.Project("conflict"); p.Eligible() || !strings.Contains(p.Skip, "disagree") || !strings.Contains(p.Skip, "full on a") {
		t.Errorf("conflict: skip = %q", p.Skip)
	}
	if p := w.Project("badlabel"); p.Eligible() || !strings.Contains(p.Skip, "refresher.window") {
		t.Errorf("badlabel: skip = %q", p.Skip)
	}
	if p := w.Project("excluded"); p.Managed || !strings.Contains(p.Skip, "exclude_projects") {
		t.Errorf("excluded: %+v", p)
	}

	cfg.AllowLabels = false
	_ = cfg.Validate()
	w = resolveWorld(t, cfg, fd)
	if p := w.Project("conflict"); !p.Eligible() || p.Settings.Mode != compose.ModeChanged {
		t.Errorf("labels must be ignored: %+v", p)
	}
}

func TestResolverEnableLabelOptsInExcludedImage(t *testing.T) {
	fd := newFakeDocker()
	fd.addImage("sha256:samba", "ghcr.io/jfhack/samba:latest", "ghcr.io/jfhack/samba@"+digestA)
	on := map[string]string{compose.LabelEnable: "true"}
	fd.addService("files", "samba", "ghcr.io/jfhack/samba:latest", "sha256:samba", true, on)
	fd.addService("files", "backup", "ghcr.io/jfhack/samba:latest", "sha256:samba", true, nil)
	fd.addService("skipped", "samba", "ghcr.io/jfhack/samba:latest", "sha256:samba", true, on)

	cfg := config.Default()
	cfg.ExcludeImages = []string{"*:latest", "ghcr.io/jfhack/*"}
	cfg.ExcludeProjects = []string{"skipped"}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	w := resolveWorld(t, cfg, fd)
	p := w.Project("files")
	if !p.Eligible() || len(p.Tracked) != 1 || p.Tracked[0].Service != "samba" {
		t.Fatalf("tracked = %+v, want only the labelled samba", p.Tracked)
	}
	if r := reasons(p)["backup"]; !strings.Contains(r, "exclude_images") {
		t.Errorf("backup: reason %q, want exclude_images", r)
	}
	if p := w.Project("skipped"); p.Managed {
		t.Errorf("the label must not override exclude_projects: %+v", p)
	}

	cfg.AllowLabels = false
	_ = cfg.Validate()
	w = resolveWorld(t, cfg, fd)
	p = w.Project("files")
	if len(p.Tracked) != 0 || !strings.Contains(reasons(p)["samba"], "allow_labels = false") {
		t.Errorf("allow_labels = false: tracked = %+v, reasons = %v", p.Tracked, reasons(p))
	}
}

func TestInventoryCachesInspect(t *testing.T) {
	fd := newFakeDocker()
	fd.addImage("sha256:n", "docker.io/library/nginx:1.31", "nginx@"+digestA)
	fd.addService("p", "a", "nginx:1.31", "sha256:n", true, nil)
	inv := NewInventory(fd)
	for i := 0; i < 3; i++ {
		if _, err := inv.Containers(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if fd.inspects != 1 {
		t.Errorf("inspects = %d, want 1 (cached by container ID)", fd.inspects)
	}
}
