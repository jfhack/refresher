package compose

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

type Plan struct {
	Project     string   `json:"project"`
	WorkingDir  string   `json:"working_dir"`
	ConfigFiles []string `json:"config_files"`
	EnvFiles    []string `json:"env_files,omitempty"`
	Mode        Mode     `json:"mode"`
	Services    []string `json:"services"`
}

func (p Plan) Validate() error {
	var errs []error
	if p.Project == "" {
		errs = append(errs, errors.New("no project name"))
	}
	if p.WorkingDir == "" || !filepath.IsAbs(p.WorkingDir) {
		errs = append(errs, fmt.Errorf("working directory %q is not an absolute path (label %s)", p.WorkingDir, LabelWorkingDir))
	}
	if len(p.ConfigFiles) == 0 {
		errs = append(errs, fmt.Errorf("no compose files recorded (label %s); was the project started from stdin?", LabelConfigFiles))
	}
	for _, f := range p.ConfigFiles {
		if f == "-" || !filepath.IsAbs(f) {
			errs = append(errs, fmt.Errorf("compose file %q is not a file path", f))
		}
	}
	if len(p.Services) == 0 {
		errs = append(errs, errors.New("no running services"))
	}
	if _, err := ParseMode(string(p.Mode)); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (p Plan) GlobalArgs() []string {
	args := []string{"docker", "compose", "--project-name", p.Project, "--project-directory", p.WorkingDir}
	for _, f := range p.ConfigFiles {
		args = append(args, "-f", f)
	}
	for _, f := range p.EnvFiles {
		args = append(args, "--env-file", f)
	}
	return args
}

func (p Plan) ConfigArgs(quiet bool) []string {
	args := append(p.GlobalArgs(), "config")
	if quiet {
		args = append(args, "--quiet")
	}
	return args
}

// UpArgs names the services: stopped ones stay stopped, their profiles are activated.
func (p Plan) UpArgs() []string {
	return append(append(p.GlobalArgs(), "up", "-d"), p.Services...)
}

// DownArgs names the services, which also covers inactive profiles; volumes and images are kept.
func (p Plan) DownArgs() []string {
	return append(append(p.GlobalArgs(), "down"), p.Services...)
}

func (p Plan) Steps() [][]string {
	if p.Mode == ModeFull {
		return [][]string{p.DownArgs(), p.UpArgs()}
	}
	return [][]string{p.UpArgs()}
}

func ShellQuote(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		parts[i] = quoteArg(a)
	}
	return strings.Join(parts, " ")
}

func quoteArg(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./:=,@+%", r)) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}
