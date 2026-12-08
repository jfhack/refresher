package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jfhack/refresher/internal/compose"
)

type fixture struct {
	t   *testing.T
	dir string
}

func newFixture(t *testing.T) *fixture {
	return &fixture{t: t, dir: t.TempDir()}
}

func (f *fixture) write(rel, content string) {
	f.t.Helper()
	p := filepath.Join(f.dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) loader() *Loader {
	return NewLoader(Paths{ConfigFile: filepath.Join(f.dir, "config.toml"), ConfDir: filepath.Join(f.dir, "conf.d")})
}

func TestDefaultsWhenNoFiles(t *testing.T) {
	cfg, err := newFixture(t).loader().Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CheckInterval.Duration != time.Hour || cfg.Stable.Duration != time.Hour || cfg.Mode != "changed" ||
		cfg.Select != "all" || !cfg.KeepPreviousImage || !cfg.AllowLabels ||
		cfg.CommandTimeout.Duration != 10*time.Minute || cfg.VerifyTimeout.Duration != 2*time.Minute ||
		len(cfg.ExcludeImages) != 1 || cfg.ExcludeImages[0] != "*:latest" || len(cfg.Sources) != 0 {
		t.Errorf("unexpected defaults: %+v", cfg)
	}
}

func TestExplicitMissingConfigIsAnError(t *testing.T) {
	f := newFixture(t)
	l := NewLoader(Paths{}.WithConfigFile(filepath.Join(f.dir, "nope.toml")))
	if _, err := l.Load(); err == nil {
		t.Fatal("expected error for missing --config file")
	}
}

func TestLayering(t *testing.T) {
	f := newFixture(t)
	f.write("config.toml", `
stable = "2h"
window = "01:00-03:00"
exclude_images = ["*:latest", "*:edge"]
[projects.web]
stable = "30m"
mode = "full"
`)
	f.write("conf.d/10-a.toml", `
stable = "3h"
[projects.web]
window = "04:00-05:00"
`)
	f.write("conf.d/20-b.toml", `
stable = "4h"
exclude_images = []
`)
	f.write("conf.d/ignored.txt", `garbage = `)
	cfg, err := f.loader().Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Stable.Duration != 4*time.Hour {
		t.Errorf("stable = %s, want 4h (last conf.d file wins)", cfg.Stable)
	}
	if len(cfg.ExcludeImages) != 0 {
		t.Errorf("exclude_images = %v, want empty (replaced by later layer)", cfg.ExcludeImages)
	}
	if len(cfg.Sources) != 3 || !strings.HasSuffix(cfg.Sources[2], "20-b.toml") {
		t.Errorf("sources = %v", cfg.Sources)
	}

	s, err := cfg.Resolve("web", LabelSettings{})
	if err != nil {
		t.Fatal(err)
	}
	if s.Stable != 30*time.Minute || s.Mode != compose.ModeFull || s.Window.String() != "04:00-05:00" {
		t.Errorf("web settings = %+v", s)
	}
	if s.WindowFrom != "projects.web" || s.StableFrom != "projects.web" {
		t.Errorf("origins = %s %s", s.StableFrom, s.WindowFrom)
	}

	other, _ := cfg.Resolve("other", LabelSettings{})
	if other.Stable != 4*time.Hour || other.Window.String() != "01:00-03:00" || other.Mode != compose.ModeChanged {
		t.Errorf("other settings = %+v", other)
	}

	lbl, err := cfg.Resolve("web", LabelSettings{Stable: "5m", Window: "", Mode: "changed"})
	if err != nil {
		t.Fatal(err)
	}
	if lbl.Stable != 5*time.Minute || lbl.Mode != compose.ModeChanged || lbl.Window.String() != "04:00-05:00" || lbl.StableFrom != "label" {
		t.Errorf("label settings = %+v", lbl)
	}
}

func TestLabelsIgnoredWhenNotAllowed(t *testing.T) {
	f := newFixture(t)
	f.write("config.toml", "allow_labels = false\n")
	cfg, err := f.loader().Load()
	if err != nil {
		t.Fatal(err)
	}
	s, err := cfg.Resolve("p", LabelSettings{Stable: "not-a-duration", Mode: "full"})
	if err != nil {
		t.Fatalf("labels must be ignored entirely: %v", err)
	}
	if s.Mode != compose.ModeChanged {
		t.Errorf("mode = %s, want changed", s.Mode)
	}
}

func TestBadLabelValues(t *testing.T) {
	cfg := Default()
	if _, err := cfg.Resolve("p", LabelSettings{Window: "03:00"}); err == nil {
		t.Error("single-time window label must be rejected")
	}
	if _, err := cfg.Resolve("p", LabelSettings{Mode: "rolling"}); err == nil {
		t.Error("unknown mode label must be rejected")
	}
	if _, err := cfg.Resolve("p", LabelSettings{Stable: "soon"}); err == nil {
		t.Error("bad stable label must be rejected")
	}
}

func TestExclusion(t *testing.T) {
	f := newFixture(t)
	f.write("config.toml", `
exclude_projects = ["db"]
[projects.cache]
enable = false
[projects.web]
enable = true
`)
	cfg, err := f.loader().Load()
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"db": false, "cache": false, "web": true, "other": true} {
		s, _ := cfg.Resolve(name, LabelSettings{})
		if s.Enabled != want {
			t.Errorf("%s enabled = %v, want %v (%s)", name, s.Enabled, want, s.DisabledBy)
		}
	}
}

func TestValidationErrors(t *testing.T) {
	cases := map[string]string{
		"unknown top-level key":   "stabel = \"1h\"\n",
		"unknown project key":     "[projects.web]\nwindoww = \"01:00-02:00\"\n",
		"single time window":      "window = \"03:00\"\n",
		"bad window":              "window = \"25:00-26:00\"\n",
		"bad project window":      "[projects.web]\nwindow = \"3-5\"\n",
		"bad mode":                "mode = \"rolling\"\n",
		"bad project mode":        "[projects.web]\nmode = \"x\"\n",
		"bad select":              "select = \"some\"\n",
		"bad duration":            "stable = \"one hour\"\n",
		"negative stable":         "stable = \"-1h\"\n",
		"zero interval":           "check_interval = \"0s\"\n",
		"zero command timeout":    "command_timeout = \"0s\"\n",
		"bad log level":           "log_level = \"loud\"\n",
		"bad log format":          "log_format = \"xml\"\n",
		"wrong type":              "keep_previous_image = \"yes\"\n",
		"empty exclude pattern":   "exclude_images = [\"\"]\n",
		"toml syntax":             "stable = \n",
		"unknown key in conf.d/1": "",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			if content == "" {
				f.write("conf.d/1.toml", "bogus = 1\n")
			} else {
				f.write("config.toml", content)
			}
			if _, err := f.loader().Load(); err == nil {
				t.Fatalf("expected an error for %q", content)
			}
		})
	}
}

func TestImageExclusionGlob(t *testing.T) {
	cfg := Default()
	cfg.ExcludeImages = []string{"*:latest", "ghcr.io/acme/*", "docker.io/library/postgres:1?"}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	cases := map[string]bool{
		"docker.io/library/nginx:latest":  true,
		"docker.io/library/nginx:1.31":    false,
		"ghcr.io/acme/app:1":              true,
		"ghcr.io/acme/team/app:1":         true,
		"docker.io/library/postgres:16":   true,
		"docker.io/library/postgres:16.1": false,
	}
	for ref, want := range cases {
		if got, _ := cfg.ImageExcluded(ref); got != want {
			t.Errorf("ImageExcluded(%s) = %v, want %v", ref, got, want)
		}
	}
}

func TestEncodeRoundTrip(t *testing.T) {
	f := newFixture(t)
	f.write("config.toml", "stable = \"90m\"\n[projects.web]\nmode = \"full\"\n")
	cfg, err := f.loader().Load()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := cfg.Encode(&buf); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{`stable = "1h30m"`, `check_interval = "1h"`, `[projects.web]`, `mode = "full"`} {
		if !strings.Contains(out, want) {
			t.Errorf("encoded config lacks %q:\n%s", want, out)
		}
	}
	f2 := newFixture(t)
	f2.write("config.toml", out)
	back, err := f2.loader().Load()
	if err != nil {
		t.Fatalf("re-loading encoded config: %v\n%s", err, out)
	}
	if back.Stable != cfg.Stable || *back.Projects["web"].Mode != "full" {
		t.Errorf("round trip mismatch")
	}
}

func TestFormatDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		time.Hour: "1h", 90 * time.Minute: "1h30m", 10 * time.Minute: "10m", 150 * time.Second: "2m30s",
		0: "0s", 1500 * time.Millisecond: "1.5s", 6 * time.Hour: "6h",
	} {
		if got := FormatDuration(d); got != want {
			t.Errorf("FormatDuration(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestExampleConfigMatchesDefaults(t *testing.T) {
	raw, err := os.ReadFile("../../config.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "#") && len(line) > 1 && line[1] != ' ' {
			line = line[1:]
		}
		b.WriteString(line + "\n")
	}
	f := newFixture(t)
	f.write("config.toml", b.String())
	cfg, err := f.loader().Load()
	if err != nil {
		t.Fatalf("uncommented example does not load: %v", err)
	}
	var got, want bytes.Buffer
	cfg.Projects = map[string]ProjectConfig{}
	cfg.Sources = nil
	_ = cfg.Encode(&got)
	_ = Default().Encode(&want)
	if got.String() != want.String() {
		t.Errorf("example values differ from defaults:\n--- example\n%s\n--- defaults\n%s", got.String(), want.String())
	}
}
