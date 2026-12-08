package scheduler

import (
	"slices"
	"sort"
	"time"
)

type Clock interface{ Now() time.Time }

type SystemClock struct{}

func (SystemClock) Now() time.Time { return time.Now() }

type Backoff struct {
	Initial, Max time.Duration
}

func DefaultBackoff() Backoff { return Backoff{Initial: 30 * time.Minute, Max: 6 * time.Hour} }

func (b Backoff) Delay(failures int) time.Duration {
	d := b.Initial
	for i := 1; i < failures && d < b.Max; i++ {
		d *= 2
	}
	return min(d, b.Max)
}

type Debounce struct {
	RemoteDigest string    `json:"remote_digest,omitempty"`
	ChangedAt    time.Time `json:"changed_at,omitzero"`
}

func (d *Debounce) Observe(digest string, now time.Time) bool {
	if digest == d.RemoteDigest && !d.ChangedAt.IsZero() {
		return false
	}
	d.RemoteDigest, d.ChangedAt = digest, now
	return true
}

func (d Debounce) Known() bool { return d.RemoteDigest != "" && !d.ChangedAt.IsZero() }

func (d Debounce) StableAt(stable time.Duration) time.Time { return d.ChangedAt.Add(stable) }

type ImageInfo struct {
	Debounce
	Ref          string
	BackoffUntil time.Time
	LocalID      string
	LocalDigests []string
}

func (i ImageInfo) Pulled() bool { return slices.Contains(i.LocalDigests, i.RemoteDigest) }

type ServiceInfo struct {
	Service      string
	Ref          string
	ImageID      string
	ImageDigests []string
	Build        *BuildInfo // set for a service refresher rebuilds
}

// BuildInfo: BuiltID is the image refresher last saw or built for the service, from BuiltFrom.
type BuildInfo struct {
	TagID     string
	BuiltID   string
	BuiltFrom map[string]string // base image → digest
	Bases     []string
}

type ProjectInfo struct {
	Name         string
	Stable       time.Duration
	Window       Window
	BackoffUntil time.Time
	Building     bool
	Services     []ServiceInfo
}

type Wait string

const (
	WaitNothing Wait = ""
	WaitStable  Wait = "stable"
	WaitPull    Wait = "pull"
	WaitBuild   Wait = "build"
	WaitBackoff Wait = "backoff"
	WaitWindow  Wait = "window"
)

type ProjectDecision struct {
	Pending    bool
	Outdated   []string
	ReadyAt    time.Time
	Waiting    Wait
	NextWindow time.Time
	Build      []string // services to rebuild now; set only when the build may start
}

type Decision struct {
	Pulls    []string
	Builds   []string // projects whose build may start, in order
	Projects map[string]ProjectDecision
	Redeploy string
	// Wake is when the decision next changes with time alone; zero if never.
	Wake time.Time
}

func (d *Decision) wakeAt(t time.Time) {
	if !t.IsZero() && (d.Wake.IsZero() || t.Before(d.Wake)) {
		d.Wake = t
	}
}

type Situation struct {
	Now      time.Time
	Images   map[string]ImageInfo
	Bases    map[string]Debounce
	Projects []ProjectInfo
}

// Outdated: the local tag lacks the remote digest, or the container runs another image.
func Outdated(svc ServiceInfo, img ImageInfo) bool {
	if !img.Known() {
		return false
	}
	if slices.Contains(svc.ImageDigests, img.RemoteDigest) {
		return false
	}
	if !img.Pulled() {
		return true
	}
	return img.LocalID != "" && svc.ImageID != img.LocalID
}

// BuildOutdated: changed lists the bases with a new digest since the running image was built;
// deploy means refresher built a newer image that doesn't run yet.
func BuildOutdated(svc ServiceInfo, bases map[string]Debounce) (changed []string, deploy bool) {
	b := svc.Build
	switch {
	case b == nil || b.BuiltID == "":
		return nil, false
	case b.BuiltID == b.TagID && svc.ImageID != b.TagID:
		return nil, true
	case b.BuiltID != svc.ImageID:
		return nil, false // rebuilt by someone else; the record starts over
	}
	for _, ref := range b.Bases {
		d, ok := bases[ref]
		if from := b.BuiltFrom[ref]; ok && d.Known() && from != "" && from != d.RemoteDigest {
			changed = append(changed, ref)
		}
	}
	return changed, false
}

func (s Situation) Decide() Decision {
	d := Decision{Projects: map[string]ProjectDecision{}}

	minStable := map[string]time.Duration{}
	for _, p := range s.Projects {
		for _, svc := range p.Services {
			if cur, ok := minStable[svc.Ref]; !ok || p.Stable < cur {
				minStable[svc.Ref] = p.Stable
			}
		}
	}
	for ref, stable := range minStable {
		img, ok := s.Images[ref]
		if !ok || !img.Known() || img.Pulled() {
			continue
		}
		at := img.StableAt(stable)
		if img.BackoffUntil.After(at) {
			at = img.BackoffUntil
		}
		if s.Now.Before(at) {
			d.wakeAt(at)
			continue
		}
		d.Pulls = append(d.Pulls, ref)
	}
	sort.Strings(d.Pulls)

	projects := append([]ProjectInfo(nil), s.Projects...)
	sort.Slice(projects, func(i, j int) bool { return projects[i].Name < projects[j].Name })
	for _, p := range projects {
		pd := s.decideProject(p)
		d.Projects[p.Name] = pd
		switch {
		case !pd.Pending:
		case len(pd.Build) > 0:
			d.Builds = append(d.Builds, p.Name)
		case pd.Waiting == WaitNothing && d.Redeploy == "":
			d.Redeploy = p.Name
		case pd.Waiting == WaitNothing:
			d.wakeAt(s.Now) // ready too; next after Redeploy
		case pd.Waiting == WaitStable:
			d.wakeAt(pd.ReadyAt)
		case pd.Waiting == WaitBackoff:
			d.wakeAt(p.BackoffUntil)
		case pd.Waiting == WaitWindow:
			d.wakeAt(pd.NextWindow)
		}
	}
	return d
}

func (s Situation) decideProject(p ProjectInfo) ProjectDecision {
	var pd ProjectDecision
	outdated := map[string]bool{}
	var build []string
	allPulled := true
	stableAt := func(d Debounce) {
		if at := d.StableAt(p.Stable); at.After(pd.ReadyAt) {
			pd.ReadyAt = at
		}
	}
	for _, svc := range p.Services {
		if svc.Build != nil {
			changed, deploy := BuildOutdated(svc, s.Bases)
			for _, ref := range changed {
				outdated[ref] = true
				stableAt(s.Bases[ref])
			}
			if len(changed) > 0 && !slices.Contains(build, svc.Service) {
				build = append(build, svc.Service)
			}
			if deploy {
				outdated[svc.Ref] = true
			}
			continue
		}
		img, ok := s.Images[svc.Ref]
		if !ok || !Outdated(svc, img) {
			continue
		}
		outdated[svc.Ref] = true
		stableAt(img.Debounce)
		if !img.Pulled() {
			allPulled = false
		}
	}
	if len(outdated) == 0 {
		return pd
	}
	pd.Pending = true
	for ref := range outdated {
		pd.Outdated = append(pd.Outdated, ref)
	}
	sort.Strings(pd.Outdated)
	switch {
	case p.Building:
		pd.Waiting = WaitBuild
	case s.Now.Before(pd.ReadyAt):
		pd.Waiting = WaitStable
	case !allPulled:
		pd.Waiting = WaitPull
	case s.Now.Before(p.BackoffUntil):
		pd.Waiting = WaitBackoff
	case len(build) > 0: // building leaves the containers alone: no window
		pd.Waiting = WaitBuild
		sort.Strings(build)
		pd.Build = build
	case !p.Window.Contains(s.Now):
		pd.Waiting = WaitWindow
		pd.NextWindow = p.Window.Next(s.Now)
	}
	return pd
}
