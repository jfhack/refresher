package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jfhack/refresher/internal/compose"
	"github.com/jfhack/refresher/internal/config"
	"github.com/jfhack/refresher/internal/dockerfile"
	"github.com/jfhack/refresher/internal/scheduler"
	"github.com/jfhack/refresher/internal/state"
)

type ServiceBuild struct {
	Spec   *compose.BuildSpec
	Images []string // base images read from the Dockerfile
	Err    error    // why they couldn't be read
}

// BuildInspector reads build sections and Dockerfiles; results are reused until a file changes.
type BuildInspector struct {
	cmds Commands
	ttl  time.Duration

	mu    sync.Mutex
	cache map[string]*buildEntry
}

type buildEntry struct {
	key      string
	at       time.Time
	files    map[string]fileStamp
	services map[string]ServiceBuild
	err      error
}

type fileStamp struct {
	mod  int64
	size int64
}

func stamp(path string) fileStamp {
	st, err := os.Stat(path)
	if err != nil {
		return fileStamp{-1, -1}
	}
	return fileStamp{st.ModTime().UnixNano(), st.Size()}
}

func NewBuildInspector(cmds Commands) *BuildInspector {
	return &BuildInspector{cmds: cmds, ttl: 10 * time.Minute, cache: map[string]*buildEntry{}}
}

func (b *BuildInspector) Inspect(ctx context.Context, plan compose.Plan, services []string, timeout time.Duration) (map[string]ServiceBuild, error) {
	argv := plan.ConfigJSONArgs(services)
	key := strings.Join(argv, "\x00")
	b.mu.Lock()
	e := b.cache[plan.Project]
	b.mu.Unlock()
	if e != nil && e.key == key && time.Since(e.at) < b.ttl && e.fresh() {
		return e.services, e.err
	}
	e = &buildEntry{key: key, at: time.Now(), files: map[string]fileStamp{}}
	for _, f := range slices.Concat(plan.ConfigFiles, plan.EnvFiles, []string{filepath.Join(plan.WorkingDir, ".env")}) {
		e.files[f] = stamp(f)
	}
	res, err := b.cmds.Run(ctx, argv, compose.RunOptions{Dir: plan.WorkingDir, Timeout: timeout, Capture: true, Silent: true, Attrs: []any{"project", plan.Project}})
	if err == nil {
		var specs map[string]*compose.BuildSpec
		if specs, err = compose.ParseBuildSpecs([]byte(res.Stdout)); err == nil {
			e.services = map[string]ServiceBuild{}
			for name, spec := range specs {
				sb := ServiceBuild{Spec: spec}
				sb.Images, sb.Err = e.baseImages(spec)
				e.services[name] = sb
			}
		}
	} else {
		err = fmt.Errorf("docker compose config: %w", err)
	}
	e.err = err
	if ctx.Err() == nil {
		b.mu.Lock()
		b.cache[plan.Project] = e
		b.mu.Unlock()
	}
	return e.services, e.err
}

func (e *buildEntry) baseImages(spec *compose.BuildSpec) ([]string, error) {
	src, name := spec.Inline, "dockerfile_inline"
	if src == "" {
		if spec.Remote() {
			return nil, fmt.Errorf("the build context %s is remote", spec.Context)
		}
		name = spec.DockerfilePath()
		e.files[name] = stamp(name)
		data, err := os.ReadFile(name)
		if err != nil {
			return nil, err
		}
		src = string(data)
	}
	images, err := dockerfile.BaseImages(src, dockerfile.Build{Args: spec.ArgValues(), Target: spec.Target, Contexts: spec.Contexts})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return images, nil
}

func (e *buildEntry) fresh() bool {
	for f, s := range e.files {
		if stamp(f) != s {
			return false
		}
	}
	return true
}

type BuildJob struct {
	Plan     compose.Plan
	Services []string
	Images   map[string]string            // service → image name
	Running  map[string]string            // service → image ID it runs
	Content  map[string]string            // service → what it runs, see runningContent
	Bases    map[string]map[string]string // service → base image → digest the build starts from
	Timeout  time.Duration
	Reason   string
}

// BuildJobFor builds services, or every service refresher rebuilds when services is nil.
func BuildJobFor(mp *ManagedProject, services []string, st *state.State, reason string) BuildJob {
	job := BuildJob{Plan: mp.Plan(), Timeout: mp.Settings.BuildTimeout, Reason: reason,
		Images: map[string]string{}, Running: map[string]string{}, Content: map[string]string{}, Bases: map[string]map[string]string{}}
	for _, b := range mp.Built {
		if services != nil && !slices.Contains(services, b.Service) {
			continue
		}
		if !slices.Contains(job.Services, b.Service) {
			job.Services = append(job.Services, b.Service)
		}
		job.Images[b.Service], job.Running[b.Service], job.Content[b.Service] = b.Ref.String(), b.ImageID, b.Content
		bases := map[string]string{}
		for _, ref := range b.Bases {
			if img := st.Images[ref.String()]; img != nil && img.Known() {
				bases[ref.String()] = img.RemoteDigest
			}
		}
		job.Bases[b.Service] = bases
	}
	slices.Sort(job.Services)
	return job
}

// Builder runs one build at a time; it doesn't need apply.lock, a build leaves the containers alone.
type Builder struct {
	api     DockerAPI
	cmds    Commands
	store   *state.Store
	janitor *Janitor
	log     *slog.Logger
	clock   scheduler.Clock
	backoff scheduler.Backoff

	mu       sync.Mutex
	project  string
	wg       sync.WaitGroup
	done     chan struct{}
	finished atomic.Uint64
}

func NewBuilder(api DockerAPI, cmds Commands, store *state.Store, janitor *Janitor, log *slog.Logger, clock scheduler.Clock) *Builder {
	return &Builder{api: api, cmds: cmds, store: store, janitor: janitor, log: log, clock: clock,
		backoff: scheduler.DefaultBackoff(), done: make(chan struct{}, 1)}
}

// Building names the project being built, or "".
func (b *Builder) Building() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.project
}

// Done receives after each background build.
func (b *Builder) Done() <-chan struct{} { return b.done }

func (b *Builder) Wait() { b.wg.Wait() }

// Finished counts saved builds; it changes inside the state lock.
func (b *Builder) Finished() uint64 { return b.finished.Load() }

func (b *Builder) claim(project string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.project != "" {
		return false
	}
	b.project = project
	return true
}

func (b *Builder) release() {
	b.mu.Lock()
	b.project = ""
	b.mu.Unlock()
}

// Start builds in the background until done, failed, or ctx ends; false if a build is running.
func (b *Builder) Start(ctx context.Context, job BuildJob) bool {
	if !b.claim(job.Plan.Project) {
		return false
	}
	if err := b.begin(job); err != nil {
		b.release()
		b.log.Error("build not started", "project", job.Plan.Project, "error", err)
		return false
	}
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		_ = b.build(ctx, job)
		b.release()
		select {
		case b.done <- struct{}{}:
		default:
		}
	}()
	return true
}

func (b *Builder) Build(ctx context.Context, job BuildJob) error {
	if !b.claim(job.Plan.Project) {
		return errors.New("another build is running")
	}
	defer b.release()
	if err := b.begin(job); err != nil {
		return err
	}
	return b.build(ctx, job)
}

func (b *Builder) begin(job BuildJob) error {
	if len(job.Services) == 0 {
		return errors.New("no service to build")
	}
	if _, err := b.store.Update(func(st *state.State) error {
		st.Project(job.Plan.Project).BuildStarted = b.clock.Now()
		return nil
	}); err != nil {
		return fmt.Errorf("saving state before the build: %w", err)
	}
	return nil
}

func (b *Builder) build(ctx context.Context, job BuildJob) error {
	project := job.Plan.Project
	log := b.log.With("project", project)
	work := context.WithoutCancel(ctx)
	before := map[string]string{}
	for svc, ref := range job.Images {
		before[svc] = b.imageID(work, ref)
	}
	argv := job.Plan.BuildArgs(job.Services)
	log.Info("build starting", "reason", job.Reason, "services", strings.Join(job.Services, ","), "timeout", config.FormatDuration(job.Timeout))
	log.Info("running", "cmd", compose.ShellQuote(argv), "dir", job.Plan.WorkingDir)
	_, err := b.cmds.Run(ctx, argv, compose.RunOptions{Dir: job.Plan.WorkingDir, Timeout: job.Timeout, Attrs: []any{"project", project}})
	if err != nil {
		cancelled := ctx.Err() != nil
		var delay time.Duration
		_, _ = b.store.Update(func(st *state.State) error {
			p := st.Project(project)
			p.BuildStarted = time.Time{}
			if cancelled {
				return nil
			}
			now := b.clock.Now()
			p.Phase, p.BuildError, p.LastAttempt = state.PhaseFailed, err.Error(), now
			p.Failures++
			delay = b.backoff.Delay(p.Failures)
			p.BackoffUntil = now.Add(delay)
			return nil
		})
		if cancelled {
			log.Warn("build interrupted; nothing changed, it runs again when due")
			return err
		}
		log.Error("build failed; the containers are unchanged", "error", err, "retry_in", config.FormatDuration(delay))
		return fmt.Errorf("docker compose build: %w", err)
	}

	after, content := map[string]string{}, map[string]string{}
	var changed []string
	for svc, ref := range job.Images {
		img, err := b.api.InspectImage(work, ref)
		if err != nil {
			continue
		}
		after[svc], content[svc] = img.ID, img.ContentID()
		if !img.Contains(job.Content[svc]) {
			changed = append(changed, svc)
		}
	}
	if _, err := b.store.Update(func(st *state.State) error {
		p := st.Project(project)
		if p.BuildError != "" {
			p.Failures, p.BackoffUntil = 0, time.Time{}
			if p.Phase == state.PhaseFailed && !p.TakenDown {
				p.Phase = state.PhasePending
			}
		}
		p.BuildStarted, p.BuildError = time.Time{}, ""
		if p.Builds == nil {
			p.Builds = map[string]*state.Build{}
		}
		for svc, c := range content {
			if c != "" {
				p.Builds[svc] = &state.Build{ImageID: c, Bases: job.Bases[svc]}
			}
		}
		b.finished.Add(1)
		return nil
	}); err != nil {
		return fmt.Errorf("saving the build: %w", err)
	}
	if len(changed) == 0 {
		log.Info("build finished; the image is the same, nothing to redeploy", "services", strings.Join(job.Services, ","))
	} else {
		slices.Sort(changed)
		log.Info("build finished; the redeploy follows (in the project's window)", "changed", strings.Join(changed, ","))
	}
	for svc, old := range before {
		if old != "" && old != after[svc] && old != job.Running[svc] {
			b.janitor.RemoveIfUnused(work, old, "replaced by a build of "+project)
		}
	}
	return nil
}

// imageID: "" if there is no such image.
func (b *Builder) imageID(ctx context.Context, ref string) string {
	img, err := b.api.InspectImage(ctx, ref)
	if err != nil {
		return ""
	}
	return img.ID
}
