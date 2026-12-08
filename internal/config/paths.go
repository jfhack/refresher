package config

import (
	"errors"
	"os"
	"path/filepath"
)

type Paths struct {
	ConfigFile     string
	ConfDir        string
	StateDir       string
	System         bool
	ExplicitConfig bool
}

func DefaultPaths() (Paths, error) {
	if os.Geteuid() == 0 {
		return Paths{
			ConfigFile: "/etc/refresher/config.toml",
			ConfDir:    "/etc/refresher/conf.d",
			StateDir:   "/var/lib/refresher",
			System:     true,
		}, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return Paths{}, errors.New("cannot find the home directory (HOME is unset); pass --config and --state-dir")
	}
	configHome := os.Getenv("XDG_CONFIG_HOME")
	if configHome == "" || !filepath.IsAbs(configHome) {
		configHome = filepath.Join(home, ".config")
	}
	stateHome := os.Getenv("XDG_STATE_HOME")
	if stateHome == "" || !filepath.IsAbs(stateHome) {
		stateHome = filepath.Join(home, ".local", "state")
	}
	return Paths{
		ConfigFile: filepath.Join(configHome, "refresher", "config.toml"),
		ConfDir:    filepath.Join(configHome, "refresher", "conf.d"),
		StateDir:   filepath.Join(stateHome, "refresher"),
	}, nil
}

func (p Paths) WithConfigFile(file string) Paths {
	if file == "" {
		return p
	}
	if abs, err := filepath.Abs(file); err == nil {
		file = abs
	}
	p.ConfigFile = file
	p.ConfDir = filepath.Join(filepath.Dir(file), "conf.d")
	p.ExplicitConfig = true
	return p
}

func (p Paths) WithStateDir(dir string) Paths {
	if dir == "" {
		return p
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	p.StateDir = dir
	return p
}
