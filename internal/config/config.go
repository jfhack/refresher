package config

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/jfhack/refresher/internal/compose"
	"github.com/jfhack/refresher/internal/scheduler"
)

const (
	SelectAll     = "all"
	SelectLabeled = "labeled"
)

type Config struct {
	CheckInterval     Duration                 `toml:"check_interval"`
	Stable            Duration                 `toml:"stable"`
	Window            string                   `toml:"window"`
	Mode              string                   `toml:"mode"`
	Select            string                   `toml:"select"`
	ExcludeProjects   []string                 `toml:"exclude_projects"`
	ExcludeImages     []string                 `toml:"exclude_images"`
	Rebuild           bool                     `toml:"rebuild"`
	KeepPreviousImage bool                     `toml:"keep_previous_image"`
	AllowLabels       bool                     `toml:"allow_labels"`
	CommandTimeout    Duration                 `toml:"command_timeout"`
	BuildTimeout      Duration                 `toml:"build_timeout"`
	VerifyTimeout     Duration                 `toml:"verify_timeout"`
	LogLevel          string                   `toml:"log_level"`
	LogFormat         string                   `toml:"log_format"`
	Projects          map[string]ProjectConfig `toml:"projects"`

	Sources []string `toml:"-"`

	window        scheduler.Window
	mode          compose.Mode
	imageMatcher  *GlobSet
	projectWindow map[string]scheduler.Window
}

type ProjectConfig struct {
	Stable       *Duration `toml:"stable,omitempty"`
	Window       *string   `toml:"window,omitempty"`
	Mode         *string   `toml:"mode,omitempty"`
	Enable       *bool     `toml:"enable,omitempty"`
	Rebuild      *bool     `toml:"rebuild,omitempty"`
	BuildTimeout *Duration `toml:"build_timeout,omitempty"`
}

func Default() *Config {
	c := &Config{
		CheckInterval:     NewDuration(time.Hour),
		Stable:            NewDuration(time.Hour),
		Window:            "",
		Mode:              string(compose.ModeChanged),
		Select:            SelectAll,
		ExcludeProjects:   []string{},
		ExcludeImages:     []string{"*:latest"},
		KeepPreviousImage: true,
		AllowLabels:       true,
		CommandTimeout:    NewDuration(10 * time.Minute),
		BuildTimeout:      NewDuration(time.Hour),
		VerifyTimeout:     NewDuration(2 * time.Minute),
		LogLevel:          "info",
		LogFormat:         "text",
		Projects:          map[string]ProjectConfig{},
	}
	if err := c.Validate(); err != nil {
		panic("built-in defaults are invalid: " + err.Error())
	}
	return c
}

// Validate must be called after any change to the exported fields.
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if c.CheckInterval.Duration < time.Second {
		add("check_interval must be at least 1s, got %s", c.CheckInterval)
	}
	if c.Stable.Duration < 0 {
		add("stable must not be negative, got %s", c.Stable)
	}
	if c.CommandTimeout.Duration <= 0 {
		add("command_timeout must be positive, got %s", c.CommandTimeout)
	}
	if c.BuildTimeout.Duration <= 0 {
		add("build_timeout must be positive, got %s", c.BuildTimeout)
	}
	if c.VerifyTimeout.Duration <= 0 {
		add("verify_timeout must be positive, got %s", c.VerifyTimeout)
	}
	if w, err := scheduler.ParseWindow(c.Window); err != nil {
		add("window: %v", err)
	} else {
		c.window = w
	}
	if m, err := compose.ParseMode(c.Mode); err != nil {
		add("%v", err)
	} else {
		c.mode = m
	}
	if c.Select != SelectAll && c.Select != SelectLabeled {
		add("select %q: want \"all\" or \"labeled\"", c.Select)
	}
	if _, err := ParseLogLevel(c.LogLevel); err != nil {
		add("%v", err)
	}
	if c.LogFormat != "text" && c.LogFormat != "json" {
		add("log_format %q: want \"text\" or \"json\"", c.LogFormat)
	}
	if m, err := NewGlobSet(c.ExcludeImages); err != nil {
		add("exclude_images: %v", err)
	} else {
		c.imageMatcher = m
	}

	c.projectWindow = map[string]scheduler.Window{}
	for _, name := range c.projectNames() {
		p := c.Projects[name]
		if p.Stable != nil && p.Stable.Duration < 0 {
			add("projects.%s.stable must not be negative, got %s", name, p.Stable)
		}
		if p.Window != nil {
			w, err := scheduler.ParseWindow(*p.Window)
			if err != nil {
				add("projects.%s.window: %v", name, err)
			}
			c.projectWindow[name] = w
		}
		if p.Mode != nil {
			if _, err := compose.ParseMode(*p.Mode); err != nil {
				add("projects.%s.%v", name, err)
			}
		}
		if p.BuildTimeout != nil && p.BuildTimeout.Duration <= 0 {
			add("projects.%s.build_timeout must be positive, got %s", name, p.BuildTimeout)
		}
	}
	return errors.Join(errs...)
}

func (c *Config) projectNames() []string {
	names := make([]string, 0, len(c.Projects))
	for n := range c.Projects {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func (c *Config) ImageExcluded(normalizedRef string) (bool, string) {
	return c.imageMatcher.Match(normalizedRef)
}

func (c *Config) SlogLevel() slog.Level {
	l, _ := ParseLogLevel(c.LogLevel)
	return l
}

func ParseLogLevel(s string) (slog.Level, error) {
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug, nil
	case "info", "":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	}
	return 0, fmt.Errorf("log_level %q: want debug, info, warn or error", s)
}

func (c *Config) Encode(w io.Writer) error {
	enc := toml.NewEncoder(w)
	enc.Indent = ""
	return enc.Encode(c)
}

type LabelSettings struct {
	Stable string
	Window string
	Mode   string
}

type ProjectSettings struct {
	Stable       time.Duration
	Window       scheduler.Window
	Mode         compose.Mode
	Enabled      bool
	DisabledBy   string
	Rebuild      bool // per service, the label refresher.rebuild wins
	BuildTimeout time.Duration

	StableFrom, WindowFrom, ModeFrom, RebuildFrom string
}

func (c *Config) Resolve(project string, labels LabelSettings) (ProjectSettings, error) {
	s := ProjectSettings{
		Stable:       c.Stable.Duration,
		Window:       c.window,
		Mode:         c.mode,
		Enabled:      true,
		Rebuild:      c.Rebuild,
		BuildTimeout: c.BuildTimeout.Duration,
		StableFrom:   "config",
		WindowFrom:   "config",
		ModeFrom:     "config",
		RebuildFrom:  "config",
	}
	if slices.Contains(c.ExcludeProjects, project) {
		s.Enabled, s.DisabledBy = false, "exclude_projects"
	}
	scope := "projects." + project
	if p, ok := c.Projects[project]; ok {
		if p.Stable != nil {
			s.Stable, s.StableFrom = p.Stable.Duration, scope
		}
		if p.Window != nil {
			s.Window, s.WindowFrom = c.projectWindow[project], scope
		}
		if p.Mode != nil {
			s.Mode, s.ModeFrom = compose.Mode(*p.Mode), scope
		}
		if p.Enable != nil && !*p.Enable {
			s.Enabled, s.DisabledBy = false, scope+".enable = false"
		}
		if p.Rebuild != nil {
			s.Rebuild, s.RebuildFrom = *p.Rebuild, scope
		}
		if p.BuildTimeout != nil {
			s.BuildTimeout = p.BuildTimeout.Duration
		}
	}
	if !c.AllowLabels {
		return s, nil
	}
	var errs []error
	if labels.Stable != "" {
		d, err := time.ParseDuration(labels.Stable)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("label refresher.stable=%q is not a duration", labels.Stable))
		case d < 0:
			errs = append(errs, fmt.Errorf("label refresher.stable=%q must not be negative", labels.Stable))
		default:
			s.Stable, s.StableFrom = d, "label"
		}
	}
	if labels.Window != "" {
		if w, err := scheduler.ParseWindow(labels.Window); err != nil {
			errs = append(errs, fmt.Errorf("label refresher.window: %w", err))
		} else {
			s.Window, s.WindowFrom = w, "label"
		}
	}
	if labels.Mode != "" {
		if m, err := compose.ParseMode(labels.Mode); err != nil {
			errs = append(errs, fmt.Errorf("label refresher.mode: %w", err))
		} else {
			s.Mode, s.ModeFrom = m, "label"
		}
	}
	return s, errors.Join(errs...)
}
