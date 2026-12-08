// Package state: take apply.lock before lock, never the reverse.
package state

import (
	"sort"
	"time"

	"github.com/jfhack/refresher/internal/compose"
	"github.com/jfhack/refresher/internal/scheduler"
)

const Version = 1

type Phase string

const (
	PhaseIdle     Phase = "idle"
	PhasePending  Phase = "pending"
	PhaseApplying Phase = "applying"
	PhaseFailed   Phase = "failed"
)

const (
	ResultSuccess = "success"
	ResultFailed  = "failed"
	ResultSkipped = "skipped"
)

type State struct {
	Version   int                 `json:"version"`
	UpdatedAt time.Time           `json:"updated_at,omitzero"`
	ResetAt   time.Time           `json:"reset_at,omitzero"`
	Images    map[string]*Image   `json:"images"`
	Projects  map[string]*Project `json:"projects"`
}

func New() *State {
	return &State{Version: Version, Images: map[string]*Image{}, Projects: map[string]*Project{}}
}

type Image struct {
	scheduler.Debounce
	PulledDigest     string    `json:"pulled_digest,omitempty"`
	BackoffUntil     time.Time `json:"backoff_until,omitzero"`
	Failures         int       `json:"failures,omitempty"`
	LastCheck        time.Time `json:"last_check,omitzero"`
	LastError        string    `json:"last_error,omitempty"`
	PullFailures     int       `json:"pull_failures,omitempty"`
	PullBackoffUntil time.Time `json:"pull_backoff_until,omitzero"`
	PullError        string    `json:"pull_error,omitempty"`
	LastUsed         time.Time `json:"last_used,omitzero"`
	Projects         []string  `json:"projects,omitempty"`
}

type Project struct {
	Phase           Phase             `json:"phase"`
	Plan            *compose.Plan     `json:"plan,omitempty"`
	Services        []string          `json:"services,omitempty"`
	ReplacingImages map[string]string `json:"replacing_images,omitempty"`
	TakenDown       bool              `json:"taken_down,omitempty"`
	PreviousImages  map[string]string `json:"previous_images,omitempty"`
	LastResult      string            `json:"last_result,omitempty"`
	LastError       string            `json:"last_error,omitempty"`
	LastAttempt     time.Time         `json:"last_attempt,omitzero"`
	LastSuccess     time.Time         `json:"last_success,omitzero"`
	BackoffUntil    time.Time         `json:"backoff_until,omitzero"`
	Failures        int               `json:"failures,omitempty"`
	Builds          map[string]*Build `json:"builds,omitempty"` // by service
	BuildStarted    time.Time         `json:"build_started,omitzero"`
	BuildError      string            `json:"build_error,omitempty"`

	Outdated   []string  `json:"outdated,omitempty"`
	Waiting    string    `json:"waiting,omitempty"`
	ReadyAt    time.Time `json:"ready_at,omitzero"`
	NextWindow time.Time `json:"next_window,omitzero"`
	Mode       string    `json:"mode,omitempty"`
	Stable     string    `json:"stable,omitempty"`
	Window     string    `json:"window,omitempty"`
	Skip       string    `json:"skip,omitempty"`
	LastSeen   time.Time `json:"last_seen,omitzero"`
}

// Build: the image refresher last saw or built for a service, and the base digests it came from.
type Build struct {
	ImageID string            `json:"image_id"`
	Bases   map[string]string `json:"bases,omitempty"`
}

func (s *State) Image(ref string) *Image {
	img := s.Images[ref]
	if img == nil {
		img = &Image{}
		s.Images[ref] = img
	}
	return img
}

func (s *State) Project(name string) *Project {
	p := s.Projects[name]
	if p == nil {
		p = &Project{Phase: PhaseIdle}
		s.Projects[name] = p
	}
	return p
}

func (p *Project) BuildRecord(service string) *Build {
	if p == nil {
		return nil
	}
	return p.Builds[service]
}

func (p *Project) NeedsPlan() bool {
	return p.Plan != nil && (p.TakenDown || p.Phase == PhaseApplying)
}

func (s *State) Reset(now time.Time) (kept []string) {
	projects := map[string]*Project{}
	for name, p := range s.Projects {
		if p.NeedsPlan() {
			projects[name] = p
			kept = append(kept, name)
		}
	}
	*s = State{Version: Version, ResetAt: now, Images: map[string]*Image{}, Projects: projects}
	sort.Strings(kept)
	return kept
}

func (s *State) ProjectNames() []string {
	out := make([]string, 0, len(s.Projects))
	for n := range s.Projects {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func (s *State) ImageRefs() []string {
	out := make([]string, 0, len(s.Images))
	for r := range s.Images {
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}

func (s *State) IsPreviousImage(id string) bool {
	for _, p := range s.Projects {
		for _, prev := range p.PreviousImages {
			if prev == id {
				return true
			}
		}
	}
	return false
}

func (s *State) normalize() {
	if s.Images == nil {
		s.Images = map[string]*Image{}
	}
	if s.Projects == nil {
		s.Projects = map[string]*Project{}
	}
	for k, v := range s.Images {
		if v == nil {
			delete(s.Images, k)
		}
	}
	for k, v := range s.Projects {
		if v == nil {
			delete(s.Projects, k)
		} else if v.Phase == "" {
			v.Phase = PhaseIdle
		}
	}
}
