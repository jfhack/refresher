package compose

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	LabelProject     = "com.docker.compose.project"
	LabelWorkingDir  = "com.docker.compose.project.working_dir"
	LabelConfigFiles = "com.docker.compose.project.config_files"
	LabelEnvFiles    = "com.docker.compose.project.environment_file"
	LabelService     = "com.docker.compose.service"
	LabelOneoff      = "com.docker.compose.oneoff"
)

const (
	LabelEnable = "refresher.enable"
	LabelStable = "refresher.stable"
	LabelWindow = "refresher.window"
	LabelMode   = "refresher.mode"
)

type Container struct {
	ID       string
	Name     string
	Created  time.Time
	Running  bool
	State    string
	Health   string
	ImageID  string
	Content  string // what it runs, to compare with dockerapi.ImageInspect.Contains: see ContainerSummary.ImageContent
	ImageRef string
	Labels   map[string]string
}

type Service struct {
	Name       string
	Containers []Container // newest first
}

func (s *Service) Running() bool {
	for _, c := range s.Containers {
		if c.Running {
			return true
		}
	}
	return false
}

func (s *Service) RunningContainers() []Container {
	var out []Container
	for _, c := range s.Containers {
		if c.Running {
			out = append(out, c)
		}
	}
	return out
}

func (s *Service) Label(key string) string {
	if len(s.Containers) == 0 {
		return ""
	}
	return s.Containers[0].Labels[key]
}

type Project struct {
	Name        string
	WorkingDir  string
	ConfigFiles []string
	EnvFiles    []string
	Warnings    []string

	services map[string]*Service
}

func (p *Project) Service(name string) *Service { return p.services[name] }

func (p *Project) Services() []*Service {
	out := make([]*Service, 0, len(p.services))
	for _, s := range p.services {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (p *Project) RunningServices() []string {
	var out []string
	for _, s := range p.Services() {
		if s.Running() {
			out = append(out, s.Name)
		}
	}
	return out
}

func (p *Project) Plan(mode Mode) Plan {
	return Plan{
		Project:     p.Name,
		WorkingDir:  p.WorkingDir,
		ConfigFiles: append([]string(nil), p.ConfigFiles...),
		EnvFiles:    append([]string(nil), p.EnvFiles...),
		Mode:        mode,
		Services:    p.RunningServices(),
	}
}

func GroupProjects(containers []Container) map[string]*Project {
	byProject := map[string][]Container{}
	for _, c := range containers {
		name := c.Labels[LabelProject]
		if name == "" || strings.EqualFold(c.Labels[LabelOneoff], "true") {
			continue
		}
		byProject[name] = append(byProject[name], c)
	}
	out := make(map[string]*Project, len(byProject))
	for name, cs := range byProject {
		sort.SliceStable(cs, func(i, j int) bool {
			if !cs[i].Created.Equal(cs[j].Created) {
				return cs[i].Created.After(cs[j].Created)
			}
			return cs[i].ID < cs[j].ID
		})
		newest := cs[0]
		p := &Project{
			Name:        name,
			WorkingDir:  newest.Labels[LabelWorkingDir],
			ConfigFiles: splitPaths(newest.Labels[LabelConfigFiles], newest.Labels[LabelWorkingDir]),
			EnvFiles:    splitPaths(newest.Labels[LabelEnvFiles], newest.Labels[LabelWorkingDir]),
			services:    map[string]*Service{},
		}
		for _, key := range []string{LabelWorkingDir, LabelConfigFiles, LabelEnvFiles} {
			for _, c := range cs[1:] {
				if c.Labels[key] != newest.Labels[key] {
					p.Warnings = append(p.Warnings, fmt.Sprintf(
						"label %s differs between containers: using %q from the newest container %s, %s has %q",
						key, newest.Labels[key], newest.Name, c.Name, c.Labels[key]))
					break
				}
			}
		}
		for _, c := range cs {
			svcName := c.Labels[LabelService]
			if svcName == "" {
				continue
			}
			s := p.services[svcName]
			if s == nil {
				s = &Service{Name: svcName}
				p.services[svcName] = s
			}
			s.Containers = append(s.Containers, c)
		}
		out[name] = p
	}
	return out
}

func splitPaths(v, workingDir string) []string {
	var out []string
	for _, s := range strings.Split(v, ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if !filepath.IsAbs(s) && workingDir != "" {
			s = filepath.Join(workingDir, s)
		}
		out = append(out, s)
	}
	return out
}
