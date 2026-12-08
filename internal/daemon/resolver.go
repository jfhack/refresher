package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/jfhack/refresher/internal/compose"
	"github.com/jfhack/refresher/internal/config"
	"github.com/jfhack/refresher/internal/dockerapi"
	"github.com/jfhack/refresher/internal/registry"
)

type TrackedService struct {
	Service       string
	ContainerID   string
	ContainerName string
	Ref           registry.Reference
	ImageID       string
	Content       string // ContentID of ImageID: compare this, not ImageID
	ImageDigests  []string
}

type UntrackedService struct {
	Service string
	Image   string
	Reason  string
}

// BuiltService: a service refresher rebuilds when one of its base images changes.
type BuiltService struct {
	Service       string
	ContainerID   string
	ContainerName string
	Ref           registry.Reference // the image the build tags
	ImageID       string             // running
	TagID         string             // what Ref points to now
	Content       string             // ContentIDs of ImageID and TagID
	TagContent    string
	Bases         []registry.Reference
	BasesFrom     string
	Skipped       []string // base images not watched, and why
}

type LocalImage struct {
	Ref     registry.Reference
	Present bool
	ID      string
	Content string
	Digests []string
	image   dockerapi.ImageInspect
}

// Contains: whether a container that runs content (see runningContent) runs this image.
func (l *LocalImage) Contains(content string) bool {
	return l.Present && l.image.Contains(content)
}

type ManagedProject struct {
	Project   *compose.Project
	Settings  config.ProjectSettings
	Managed   bool
	Skip      string
	Tracked   []TrackedService
	Built     []BuiltService
	Untracked []UntrackedService
}

func (m *ManagedProject) Name() string { return m.Project.Name }

func (m *ManagedProject) Plan() compose.Plan { return m.Project.Plan(m.Settings.Mode) }

func (m *ManagedProject) Eligible() bool { return m.Managed && m.Skip == "" }

func (m *ManagedProject) TrackedRefs() []string {
	seen := map[string]bool{}
	var out []string
	for _, t := range m.Tracked {
		if k := t.Ref.String(); !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

type World struct {
	Projects []*ManagedProject
	Images   map[string]*LocalImage
}

func (w *World) Project(name string) *ManagedProject {
	for _, p := range w.Projects {
		if p.Name() == name {
			return p
		}
	}
	return nil
}

// BuiltServices: the services refresher rebuilds, sorted.
func (m *ManagedProject) BuiltServices() []string {
	var out []string
	for _, b := range m.Built {
		if !slices.Contains(out, b.Service) {
			out = append(out, b.Service)
		}
	}
	slices.Sort(out)
	return out
}

// Refs: every image checked on the registry for the project, base images included.
func (m *ManagedProject) Refs() []registry.Reference {
	var out []registry.Reference
	for _, t := range m.Tracked {
		out = append(out, t.Ref)
	}
	return append(out, m.BaseRefs()...)
}

// BaseRefs: the base images of the project's rebuilt services.
func (m *ManagedProject) BaseRefs() []registry.Reference {
	seen := map[string]bool{}
	var out []registry.Reference
	for _, b := range m.Built {
		for _, ref := range b.Bases {
			if k := ref.String(); !seen[k] {
				seen[k] = true
				out = append(out, ref)
			}
		}
	}
	return out
}

type Resolver struct {
	cfg    *config.Config
	api    DockerAPI
	builds *BuildInspector
}

// NewResolver: builds may be nil when nothing is rebuilt.
func NewResolver(cfg *config.Config, api DockerAPI, builds *BuildInspector) *Resolver {
	return &Resolver{cfg: cfg, api: api, builds: builds}
}

func (r *Resolver) Resolve(ctx context.Context, projects map[string]*compose.Project) (*World, error) {
	w := &World{Images: map[string]*LocalImage{}}
	names := make([]string, 0, len(projects))
	for n := range projects {
		names = append(names, n)
	}
	sort.Strings(names)
	images := newImageCache(r.api)
	for _, n := range names {
		mp, err := r.resolveProject(ctx, projects[n], w, images)
		if err != nil {
			return nil, err
		}
		w.Projects = append(w.Projects, mp)
	}
	return w, nil
}

func (r *Resolver) resolveProject(ctx context.Context, p *compose.Project, w *World, images *imageCache) (*ManagedProject, error) {
	mp := &ManagedProject{Project: p}
	labels, labelErr := r.projectLabels(p)
	settings, err := r.cfg.Resolve(p.Name, labels)
	mp.Settings = settings
	switch {
	case !settings.Enabled:
		mp.Skip = "excluded by " + settings.DisabledBy
		return mp, nil
	case r.cfg.Select == config.SelectLabeled && !anyServiceEnabled(p):
		mp.Skip = `not selected: select = "labeled" and no service has the label refresher.enable=true or refresher.rebuild`
		return mp, nil
	}
	mp.Managed = true
	if labelErr != nil {
		mp.Skip = labelErr.Error()
		return mp, nil
	}
	if err != nil {
		mp.Skip = err.Error()
		return mp, nil
	}
	if len(p.RunningServices()) == 0 {
		mp.Skip = "no running services"
	}

	var candidates []buildCandidate
	for _, svc := range p.Services() {
		if !svc.Running() {
			mp.Untracked = append(mp.Untracked, UntrackedService{Service: svc.Name, Image: svc.Containers[0].ImageRef, Reason: "not running (stays stopped)"})
			continue
		}
		for _, c := range svc.RunningContainers() {
			if req := r.rebuildFor(settings, c); req != nil {
				candidates = append(candidates, buildCandidate{c: c, service: svc.Name, req: req})
				continue
			}
			t, reason, err := r.classify(ctx, c, svc.Name, w, images)
			if err != nil {
				return nil, err
			}
			if reason != "" {
				mp.Untracked = append(mp.Untracked, UntrackedService{Service: svc.Name, Image: c.ImageRef, Reason: reason})
				continue
			}
			mp.Tracked = append(mp.Tracked, *t)
		}
	}
	if err := r.resolveBuilt(ctx, mp, candidates, w, images); err != nil {
		return nil, err
	}
	return mp, nil
}

type buildCandidate struct {
	c       compose.Container
	service string
	req     *rebuildRequest
}

type rebuildRequest struct {
	images []string // listed in the label; nil = read the Dockerfile
	from   string
}

// rebuildFor returns nil when the service isn't rebuilt.
func (r *Resolver) rebuildFor(s config.ProjectSettings, c compose.Container) *rebuildRequest {
	if strings.EqualFold(c.Labels[compose.LabelEnable], "false") {
		return nil
	}
	v := ""
	if r.cfg.AllowLabels {
		v = strings.TrimSpace(c.Labels[compose.LabelRebuild])
	}
	switch {
	case v == "" && s.Rebuild:
		return &rebuildRequest{from: s.RebuildFrom}
	case v == "", strings.EqualFold(v, "false"):
		return nil
	case strings.EqualFold(v, "true"):
		return &rebuildRequest{from: "label"}
	}
	req := &rebuildRequest{from: "label"}
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			req.images = append(req.images, s)
		}
	}
	return req
}

// resolveBuilt: a candidate with a build section is rebuilt; without one it is tracked like any image.
// Digests can.t tell built images apart: the containerd image store gives them one too.
func (r *Resolver) resolveBuilt(ctx context.Context, mp *ManagedProject, cands []buildCandidate, w *World, images *imageCache) error {
	if len(cands) == 0 {
		return nil
	}
	var names []string
	for _, c := range cands {
		if !slices.Contains(names, c.service) {
			names = append(names, c.service)
		}
	}
	builds, err := map[string]ServiceBuild(nil), errors.New("build sections can't be read here")
	if r.builds != nil {
		builds, err = r.builds.Inspect(ctx, mp.Plan(), names, r.cfg.CommandTimeout.Duration)
	}
	for _, cand := range cands {
		reason := ""
		switch sb, ok := builds[cand.service]; {
		case err != nil:
			reason = "can't rebuild: " + err.Error()
		case !ok:
			t, why, err := r.classify(ctx, cand.c, cand.service, w, images)
			if err != nil {
				return err
			}
			if t != nil {
				mp.Tracked = append(mp.Tracked, *t)
				continue
			}
			reason = why
			if why == reasonNoDigest {
				reason = "no registry digest, and no build section to rebuild it from"
			}
		default:
			b, why, err := r.built(ctx, cand, sb, images)
			if err != nil {
				return err
			}
			if b != nil {
				mp.Built = append(mp.Built, *b)
				continue
			}
			reason = why
		}
		mp.Untracked = append(mp.Untracked, UntrackedService{Service: cand.service, Image: cand.c.ImageRef, Reason: reason})
	}
	return nil
}

func (r *Resolver) built(ctx context.Context, cand buildCandidate, sb ServiceBuild, images *imageCache) (*BuiltService, string, error) {
	c := cand.c
	ref, err := registry.ParseReference(c.ImageRef)
	switch {
	case err != nil:
		return nil, fmt.Sprintf("not a registry reference (%v)", err), nil
	case ref.IsPinned():
		return nil, "pinned by digest", nil
	}
	b := &BuiltService{Service: cand.service, ContainerID: c.ID, ContainerName: c.Name, ImageID: c.ImageID,
		Ref: ref, BasesFrom: "label " + compose.LabelRebuild}
	raw := cand.req.images
	if raw == nil {
		if sb.Err != nil {
			return nil, fmt.Sprintf("can't tell its base images (%v); list them in the label %s", sb.Err, compose.LabelRebuild), nil
		}
		raw, b.BasesFrom = sb.Images, "Dockerfile"
	}
	for _, s := range raw {
		ref, err := registry.ParseReference(s)
		if err != nil && cand.req.images != nil {
			return nil, fmt.Sprintf("label %s: %q is not an image reference", compose.LabelRebuild, s), nil
		}
		switch {
		case err != nil:
			b.Skipped = append(b.Skipped, s+" (not a registry reference)")
		case ref.IsPinned():
			b.Skipped = append(b.Skipped, ref.Familiar()+" (pinned by digest)")
		case cand.req.images == nil:
			if excluded, pattern := r.cfg.ImageExcluded(ref.String()); excluded {
				b.Skipped = append(b.Skipped, fmt.Sprintf("%s (matches exclude_images pattern %q)", ref.Familiar(), pattern))
				continue
			}
			fallthrough
		default:
			b.Bases = append(b.Bases, ref)
		}
	}
	if len(b.Bases) == 0 {
		why := "no base image to watch"
		if len(b.Skipped) > 0 {
			why += ": " + strings.Join(b.Skipped, ", ")
		}
		return nil, why, nil
	}
	running, found, err := images.get(ctx, c.ImageID)
	if err != nil {
		return nil, "", err
	}
	b.Content = runningContent(c, running, found)
	tag, found, err := images.get(ctx, b.Ref.String())
	if err != nil {
		return nil, "", err
	}
	if found {
		b.TagID, b.TagContent = tag.ID, tag.ContentID()
		if tag.Contains(b.Content) {
			b.Content = b.TagContent
		}
	}
	return b, "", nil
}

// runningContent: what c runs, comparable with ContentID. The container knows
// its platform manifest even when its image is gone: under the containerd
// image store a build that moves the tag deletes the old image.
func runningContent(c compose.Container, img dockerapi.ImageInspect, found bool) string {
	switch {
	case c.Content != "" && c.Content != c.ImageID:
		return c.Content
	case found:
		return img.ContentID()
	}
	return c.ImageID
}

const reasonNoDigest = "no registry digest: built locally (the label refresher.rebuild=true rebuilds it when its base images change) or never pulled"

func (r *Resolver) classify(ctx context.Context, c compose.Container, service string, w *World, images *imageCache) (*TrackedService, string, error) {
	if strings.EqualFold(c.Labels[compose.LabelEnable], "false") {
		return nil, "label refresher.enable=false", nil
	}
	ref, err := registry.ParseReference(c.ImageRef)
	if err != nil {
		return nil, fmt.Sprintf("not a registry reference (%v)", err), nil
	}
	if ref.IsPinned() {
		return nil, "pinned by digest", nil
	}
	local, ok := w.Images[ref.String()]
	if !ok {
		img, found, err := images.get(ctx, ref.String())
		if err != nil {
			return nil, "", err
		}
		local = &LocalImage{Ref: ref, Present: found}
		if found {
			local.ID, local.Content, local.image = img.ID, img.ContentID(), img
			local.Digests = ref.DigestsFor(img.RepoDigests)
		}
	}
	running, found, err := images.get(ctx, c.ImageID)
	if err != nil {
		return nil, "", err
	}
	var runningDigests []string
	if found {
		runningDigests = ref.DigestsFor(running.RepoDigests)
	}
	content := runningContent(c, running, found)
	if local.Contains(content) {
		content = local.Content
	}
	if len(local.Digests) == 0 && len(runningDigests) == 0 {
		return nil, reasonNoDigest, nil
	}
	enabled := strings.EqualFold(c.Labels[compose.LabelEnable], "true")
	if excluded, pattern := r.cfg.ImageExcluded(ref.String()); excluded && !(enabled && r.cfg.AllowLabels) {
		reason := fmt.Sprintf("matches exclude_images pattern %q", pattern)
		if enabled {
			reason += " (allow_labels = false, so refresher.enable=true can't opt it in)"
		}
		return nil, reason, nil
	}
	w.Images[ref.String()] = local
	return &TrackedService{
		Service:       service,
		ContainerID:   c.ID,
		ContainerName: c.Name,
		Ref:           ref,
		ImageID:       c.ImageID,
		Content:       content,
		ImageDigests:  runningDigests,
	}, "", nil
}

func (r *Resolver) projectLabels(p *compose.Project) (config.LabelSettings, error) {
	var ls config.LabelSettings
	if !r.cfg.AllowLabels {
		return ls, nil
	}
	var problems []string
	pick := func(key string, dst *string) {
		values := map[string][]string{}
		for _, s := range p.Services() {
			if v := strings.TrimSpace(s.Label(key)); v != "" {
				values[v] = append(values[v], s.Name)
			}
		}
		if len(values) > 1 {
			var parts []string
			for v, svcs := range values {
				parts = append(parts, fmt.Sprintf("%s on %s", v, strings.Join(svcs, ",")))
			}
			sort.Strings(parts)
			problems = append(problems, fmt.Sprintf("services disagree on label %s: %s", key, strings.Join(parts, "; ")))
			return
		}
		for v := range values {
			*dst = v
		}
	}
	pick(compose.LabelStable, &ls.Stable)
	pick(compose.LabelWindow, &ls.Window)
	pick(compose.LabelMode, &ls.Mode)
	if len(problems) > 0 {
		return ls, fmt.Errorf("%s", strings.Join(problems, "; "))
	}
	return ls, nil
}

func anyServiceEnabled(p *compose.Project) bool {
	for _, s := range p.Services() {
		if strings.EqualFold(s.Label(compose.LabelEnable), "true") {
			return true
		}
		if v := strings.TrimSpace(s.Label(compose.LabelRebuild)); v != "" && !strings.EqualFold(v, "false") {
			return true
		}
	}
	return false
}

type imageCache struct {
	api  DockerAPI
	seen map[string]*dockerapi.ImageInspect // nil value = not found
}

func newImageCache(api DockerAPI) *imageCache {
	return &imageCache{api: api, seen: map[string]*dockerapi.ImageInspect{}}
}

func (c *imageCache) get(ctx context.Context, nameOrID string) (dockerapi.ImageInspect, bool, error) {
	if v, ok := c.seen[nameOrID]; ok {
		if v == nil {
			return dockerapi.ImageInspect{}, false, nil
		}
		return *v, true, nil
	}
	img, err := c.api.InspectImage(ctx, nameOrID)
	if dockerapi.IsNotFound(err) {
		c.seen[nameOrID] = nil
		return dockerapi.ImageInspect{}, false, nil
	}
	if err != nil {
		return dockerapi.ImageInspect{}, false, err
	}
	c.seen[nameOrID] = &img
	return img, true, nil
}
