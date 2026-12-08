package compose

import (
	"encoding/json"
	"fmt"
	"path/filepath"
)

const LabelRebuild = "refresher.rebuild"

// BuildSpec is a service's build section as `docker compose config --format json` prints it.
type BuildSpec struct {
	Context    string             `json:"context"`
	Dockerfile string             `json:"dockerfile"`
	Inline     string             `json:"dockerfile_inline"`
	Args       map[string]*string `json:"args"`
	Target     string             `json:"target"`
	Contexts   map[string]string  `json:"additional_contexts"`
}

// Remote: a git or URL context, whose Dockerfile refresher can't read.
func (b *BuildSpec) Remote() bool { return b.Inline == "" && !filepath.IsAbs(b.Context) }

func (b *BuildSpec) DockerfilePath() string {
	f := b.Dockerfile
	if f == "" {
		f = "Dockerfile"
	}
	if filepath.IsAbs(f) {
		return f
	}
	return filepath.Join(b.Context, f)
}

func (b *BuildSpec) ArgValues() map[string]string {
	out := map[string]string{}
	for k, v := range b.Args {
		if v != nil {
			out[k] = *v
		}
	}
	return out
}

// ParseBuildSpecs maps service names to their build sections; services without one are absent.
func ParseBuildSpecs(configJSON []byte) (map[string]*BuildSpec, error) {
	var doc struct {
		Services map[string]struct {
			Build *BuildSpec `json:"build"`
		} `json:"services"`
	}
	if err := json.Unmarshal(configJSON, &doc); err != nil {
		return nil, fmt.Errorf("reading docker compose config output: %w", err)
	}
	out := map[string]*BuildSpec{}
	for name, s := range doc.Services {
		if s.Build != nil {
			out[name] = s.Build
		}
	}
	return out, nil
}

// ConfigJSONArgs names the services, which also activates their profiles.
func (p Plan) ConfigJSONArgs(services []string) []string {
	return append(append(p.GlobalArgs(), "config", "--format", "json"), services...)
}

func (p Plan) BuildArgs(services []string) []string {
	return append(append(p.GlobalArgs(), "build", "--pull"), services...)
}
