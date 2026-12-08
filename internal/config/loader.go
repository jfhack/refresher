package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

type Loader struct {
	paths Paths
}

func NewLoader(p Paths) *Loader { return &Loader{paths: p} }

func (l *Loader) Paths() Paths { return l.paths }

type layer struct {
	CheckInterval     *Duration                `toml:"check_interval"`
	Stable            *Duration                `toml:"stable"`
	Window            *string                  `toml:"window"`
	Mode              *string                  `toml:"mode"`
	Select            *string                  `toml:"select"`
	ExcludeProjects   *[]string                `toml:"exclude_projects"`
	ExcludeImages     *[]string                `toml:"exclude_images"`
	Rebuild           *bool                    `toml:"rebuild"`
	KeepPreviousImage *bool                    `toml:"keep_previous_image"`
	AllowLabels       *bool                    `toml:"allow_labels"`
	CommandTimeout    *Duration                `toml:"command_timeout"`
	BuildTimeout      *Duration                `toml:"build_timeout"`
	VerifyTimeout     *Duration                `toml:"verify_timeout"`
	LogLevel          *string                  `toml:"log_level"`
	LogFormat         *string                  `toml:"log_format"`
	Projects          map[string]ProjectConfig `toml:"projects"`
}

func (l *Loader) Load() (*Config, error) {
	cfg := Default()
	files, err := l.files()
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		ly, err := decodeFile(f)
		if err != nil {
			return nil, err
		}
		ly.applyTo(cfg)
		cfg.Sources = append(cfg.Sources, f)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration (%s): %w", sourcesText(cfg.Sources), err)
	}
	return cfg, nil
}

func (l *Loader) files() ([]string, error) {
	var files []string
	switch _, err := os.Stat(l.paths.ConfigFile); {
	case err == nil:
		files = append(files, l.paths.ConfigFile)
	case errors.Is(err, fs.ErrNotExist):
		if l.paths.ExplicitConfig {
			return nil, fmt.Errorf("config file %s does not exist", l.paths.ConfigFile)
		}
	default:
		return nil, fmt.Errorf("config file: %w", err)
	}
	entries, err := os.ReadDir(l.paths.ConfDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("conf.d: %w", err)
	}
	var extra []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".toml") || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		extra = append(extra, filepath.Join(l.paths.ConfDir, e.Name()))
	}
	sort.Strings(extra)
	return append(files, extra...), nil
}

func decodeFile(path string) (*layer, error) {
	var ly layer
	md, err := toml.DecodeFile(path, &ly)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		return nil, fmt.Errorf("%s: unknown key(s): %s", path, strings.Join(keys, ", "))
	}
	return &ly, nil
}

func (ly *layer) applyTo(c *Config) {
	setDur := func(dst *Duration, src *Duration) {
		if src != nil {
			*dst = *src
		}
	}
	setStr := func(dst *string, src *string) {
		if src != nil {
			*dst = *src
		}
	}
	setDur(&c.CheckInterval, ly.CheckInterval)
	setDur(&c.Stable, ly.Stable)
	setStr(&c.Window, ly.Window)
	setStr(&c.Mode, ly.Mode)
	setStr(&c.Select, ly.Select)
	if ly.ExcludeProjects != nil {
		c.ExcludeProjects = append([]string{}, *ly.ExcludeProjects...)
	}
	if ly.ExcludeImages != nil {
		c.ExcludeImages = append([]string{}, *ly.ExcludeImages...)
	}
	if ly.Rebuild != nil {
		c.Rebuild = *ly.Rebuild
	}
	if ly.KeepPreviousImage != nil {
		c.KeepPreviousImage = *ly.KeepPreviousImage
	}
	if ly.AllowLabels != nil {
		c.AllowLabels = *ly.AllowLabels
	}
	setDur(&c.CommandTimeout, ly.CommandTimeout)
	setDur(&c.BuildTimeout, ly.BuildTimeout)
	setDur(&c.VerifyTimeout, ly.VerifyTimeout)
	setStr(&c.LogLevel, ly.LogLevel)
	setStr(&c.LogFormat, ly.LogFormat)
	for name, p := range ly.Projects {
		cur := c.Projects[name]
		if p.Stable != nil {
			cur.Stable = p.Stable
		}
		if p.Window != nil {
			cur.Window = p.Window
		}
		if p.Mode != nil {
			cur.Mode = p.Mode
		}
		if p.Rebuild != nil {
			cur.Rebuild = p.Rebuild
		}
		if p.BuildTimeout != nil {
			cur.BuildTimeout = p.BuildTimeout
		}
		if p.Enable != nil {
			cur.Enable = p.Enable
		}
		c.Projects[name] = cur
	}
}

func sourcesText(sources []string) string {
	if len(sources) == 0 {
		return "built-in defaults"
	}
	return strings.Join(sources, ", ")
}
