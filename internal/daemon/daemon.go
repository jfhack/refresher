package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jfhack/refresher/internal/compose"
	"github.com/jfhack/refresher/internal/config"
	"github.com/jfhack/refresher/internal/registry"
	"github.com/jfhack/refresher/internal/scheduler"
	"github.com/jfhack/refresher/internal/state"
)

type Options struct {
	Loader           *config.Loader
	Config           *config.Config
	LogLevel         *slog.LevelVar
	Logger           *slog.Logger
	API              DockerAPI
	Commands         Commands
	Store            *state.Store
	Registry         Registry
	Clock            scheduler.Clock
	DockerHost       string
	Version          string
	Tick             time.Duration
	Rand             *rand.Rand
	LogLevelOverride string
}

type Daemon struct {
	opts       Options
	cfg        atomic.Pointer[config.Config]
	log        *slog.Logger
	api        DockerAPI
	cmds       Commands
	store      *state.Store
	registry   Registry
	clock      scheduler.Clock
	backoff    scheduler.Backoff
	rand       *rand.Rand
	inventory  *Inventory
	janitor    *Janitor
	puller     *Puller
	redeployer *Redeployer
	builds     *BuildInspector
	builder    *Builder

	nextCheck map[string]time.Time
	resetAt   time.Time
	logged    map[string]bool
}

func New(o Options) *Daemon {
	if o.Clock == nil {
		o.Clock = scheduler.SystemClock{}
	}
	if o.Tick <= 0 {
		o.Tick = 30 * time.Second
	}
	if o.Rand == nil {
		o.Rand = rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), uint64(os.Getpid())))
	}
	d := &Daemon{
		opts: o, log: o.Logger, api: o.API, cmds: o.Commands, store: o.Store, registry: o.Registry,
		clock: o.Clock, backoff: scheduler.DefaultBackoff(), rand: o.Rand,
		nextCheck: map[string]time.Time{}, logged: map[string]bool{},
	}
	d.cfg.Store(o.Config)
	d.inventory = NewInventory(o.API)
	d.janitor = NewJanitor(o.API, o.Store, o.Logger)
	d.puller = NewPuller(o.API, o.Commands, o.Store, d.janitor, o.Logger, o.Clock)
	d.redeployer = NewRedeployer(o.API, d.inventory, o.Commands, o.Store, d.janitor, o.Logger, o.Clock)
	d.builds = NewBuildInspector(o.Commands)
	d.builder = NewBuilder(o.API, o.Commands, o.Store, d.janitor, o.Logger, o.Clock)
	return d
}

func (d *Daemon) Config() *config.Config { return d.cfg.Load() }

func (d *Daemon) Run(ctx context.Context, reload <-chan struct{}) error {
	if err := d.Startup(ctx); err != nil {
		return err
	}
	d.log.Info("refresher started", "state", d.store.Path(), "check_interval", d.Config().CheckInterval.String(),
		"stable", d.Config().Stable.String(), "window", d.Config().Window, "mode", d.Config().Mode)
	for {
		wake := d.Cycle(ctx)
		if ctx.Err() != nil {
			break
		}
		sleep := d.opts.Tick
		if !wake.IsZero() {
			sleep = min(max(wake.Sub(d.clock.Now()), minSleep), d.opts.Tick)
		}
		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
		case <-reload:
			d.Reload()
		case <-d.builder.Done():
		case <-timer.C:
		}
		timer.Stop()
		if ctx.Err() != nil {
			break
		}
	}
	d.builder.Wait()
	d.log.Info("refresher stopped")
	return nil
}

func (d *Daemon) Startup(ctx context.Context) error {
	deadline := time.Now().Add(2 * time.Minute)
	delay := time.Second
	for {
		err := d.api.Ping(ctx)
		if err == nil {
			break
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return fmt.Errorf("the Docker Engine API at %s isn't reachable: %w (is Docker running, and may this user use the socket?)", d.opts.DockerHost, err)
		}
		d.log.Warn("waiting for Docker", "host", d.opts.DockerHost, "error", err, "retry_in", delay.String())
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay = min(delay*2, 15*time.Second)
	}

	res, err := d.cmds.Run(ctx, []string{"docker", "compose", "version"}, compose.RunOptions{Timeout: time.Minute, Capture: true, Silent: true})
	if err != nil {
		return fmt.Errorf("`docker compose version` failed: %w (install the Docker Compose plugin for this user)", err)
	}
	d.log.Info("docker compose found", "version", strings.TrimSpace(res.Stdout))

	if os.Getenv("DOCKER_HOST") == "" {
		res, err := d.cmds.Run(ctx, []string{"docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}"}, compose.RunOptions{Timeout: time.Minute, Capture: true, Silent: true})
		if host := strings.TrimSpace(res.Stdout); err == nil && host != "" && host != d.opts.DockerHost {
			return fmt.Errorf("the docker CLI's current context uses %s, but refresher connects to %s; set DOCKER_HOST=%s for the service so both use the same Docker daemon", host, d.opts.DockerHost, host)
		}
	}

	if d.registry == nil {
		info, err := d.api.Info(ctx)
		if err != nil {
			return fmt.Errorf("docker info: %w", err)
		}
		var insecureHosts []string
		for name, ic := range info.RegistryConfig.IndexConfigs {
			if !ic.Secure {
				insecureHosts = append(insecureHosts, name)
			}
		}
		policy := registry.NewInsecurePolicy(insecureHosts, info.RegistryConfig.InsecureRegistryCIDRs)
		d.registry = registry.NewClient(registry.NewDockerConfigStore(registry.DockerConfigPath()),
			registry.WithInsecure(policy.Insecure), registry.WithUserAgent("refresher/"+d.opts.Version))
	}

	release, err := d.store.LockApply(ctx, func() { d.log.Info("waiting for a running pull or redeploy to finish (refresher apply or reset?)") })
	if err != nil {
		return err
	}
	defer release()
	d.clearInterruptedBuilds()
	d.reconcile(ctx, true)
	return nil
}

func (d *Daemon) clearInterruptedBuilds() {
	_, err := d.store.Update(func(st *state.State) error {
		for name, p := range st.Projects {
			if !p.BuildStarted.IsZero() {
				p.BuildStarted = time.Time{}
				d.log.Warn("a build was interrupted by a crash or restart; it starts over when due", "project", name)
			}
		}
		return nil
	})
	if err != nil {
		d.log.Error("reading state failed", "error", err)
	}
}

func (d *Daemon) Reload() {
	if d.opts.Loader == nil {
		return
	}
	cfg, err := d.opts.Loader.Load()
	if err != nil {
		d.log.Error("reloading configuration failed; keeping the previous one", "error", err)
		return
	}
	if d.opts.LogLevelOverride != "" {
		cfg.LogLevel = d.opts.LogLevelOverride
	}
	d.cfg.Store(cfg)
	if d.opts.LogLevel != nil {
		d.opts.LogLevel.Set(cfg.SlogLevel())
	}
	clear(d.nextCheck)
	d.log.Info("configuration reloaded", "sources", strings.Join(cfg.Sources, ","))
}

const minSleep = time.Second

func (d *Daemon) Cycle(ctx context.Context) time.Time {
	cfg := d.Config()
	builds := d.builder.Finished()
	world, err := d.discover(ctx, cfg)
	if err != nil {
		d.log.Error("discovering projects failed", "error", err)
		return time.Time{}
	}
	d.noteOnce(world)
	nextCheck := d.checkRegistries(ctx, world)
	if ctx.Err() != nil {
		return time.Time{}
	}

	release, err := d.store.TryLockApply()
	if errors.Is(err, state.ErrBusy) {
		d.log.Debug("another refresher process is pulling or redeploying; no pulls or redeploys this cycle")
		return time.Time{}
	}
	if err != nil {
		d.log.Error("locking the state directory for a redeploy failed", "error", err)
		return time.Time{}
	}
	defer release()

	if d.reconcile(ctx, false) {
		if world, err = d.discover(ctx, cfg); err != nil {
			d.log.Error("discovering projects failed", "error", err)
			return time.Time{}
		}
	}
	dec, err := d.decide(world)
	if err != nil {
		d.log.Error("reading state failed", "error", err)
		return time.Time{}
	}
	if len(dec.Pulls) > 0 {
		for _, ref := range dec.Pulls {
			if ctx.Err() != nil {
				return time.Time{}
			}
			_ = d.puller.Pull(ctx, cfg, registry.MustParseReference(ref))
		}
		if world, err = d.discover(ctx, cfg); err != nil {
			d.log.Error("discovering projects failed", "error", err)
			return time.Time{}
		}
		if dec, err = d.decide(world); err != nil {
			d.log.Error("reading state failed", "error", err)
			return time.Time{}
		}
	}
	d.recordStatus(world, dec, builds)
	if len(dec.Builds) > 0 && d.builder.Building() == "" && ctx.Err() == nil {
		d.startBuild(ctx, world.Project(dec.Builds[0]), dec.Projects[dec.Builds[0]])
	}
	wake := earliest(nextCheck, dec.Wake)
	if dec.Redeploy == "" || ctx.Err() != nil {
		return wake
	}
	mp := world.Project(dec.Redeploy)
	pd := dec.Projects[dec.Redeploy]
	_ = d.redeployer.Apply(ctx, cfg, TargetFor(mp), "new image for "+familiarList(pd.Outdated))
	return d.clock.Now() // look again: the redeploy changed what's running
}

func (d *Daemon) startBuild(ctx context.Context, mp *ManagedProject, pd scheduler.ProjectDecision) {
	st, err := d.store.Read()
	if err != nil {
		d.log.Error("reading state failed", "error", err)
		return
	}
	d.builder.Start(ctx, BuildJobFor(mp, pd.Build, st, "new image for "+familiarList(pd.Outdated)))
}

func earliest(a, b time.Time) time.Time {
	if a.IsZero() || (!b.IsZero() && b.Before(a)) {
		return b
	}
	return a
}

func (d *Daemon) discover(ctx context.Context, cfg *config.Config) (*World, error) {
	projects, err := d.inventory.Projects(ctx)
	if err != nil {
		return nil, err
	}
	return NewResolver(cfg, d.api, d.builds).Resolve(ctx, projects)
}

func (d *Daemon) reconcile(ctx context.Context, startup bool) bool {
	st, err := d.store.Update(func(*state.State) error { return nil }) // repairs a corrupt file
	if err != nil {
		d.log.Error("reading state failed", "error", err)
		return false
	}
	now := d.clock.Now()
	ran := false
	for _, name := range st.ProjectNames() {
		p := st.Projects[name]
		if p.Plan == nil || ctx.Err() != nil {
			continue
		}
		switch {
		case p.Phase == state.PhaseApplying:
			why := "a redeploy was interrupted"
			if startup {
				why = "a redeploy was interrupted by a crash or restart"
			}
			_ = d.redeployer.Recover(ctx, d.Config(), name, why)
			ran = true
		case p.Phase == state.PhaseFailed && p.TakenDown && !now.Before(p.BackoffUntil):
			_ = d.redeployer.Recover(ctx, d.Config(), name, "retrying: a failed full-mode redeploy left the services down")
			ran = true
		}
	}
	return ran
}

func (d *Daemon) checkRegistries(ctx context.Context, world *World) (next time.Time) {
	cfg := d.Config()
	users := map[string][]string{}
	refs := map[string]registry.Reference{}
	for _, mp := range world.Projects {
		if !mp.Eligible() {
			continue
		}
		for _, ref := range mp.Refs() {
			k := ref.String()
			refs[k] = ref
			if !slices.Contains(users[k], mp.Name()) {
				users[k] = append(users[k], mp.Name())
			}
		}
	}
	keys := make([]string, 0, len(refs))
	for k := range refs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	maps.DeleteFunc(d.nextCheck, func(k string, _ time.Time) bool { _, ok := refs[k]; return !ok })

	st, err := d.store.Read()
	if err != nil {
		st = state.New()
	} else if !st.ResetAt.Equal(d.resetAt) {
		clear(d.nextCheck) // after refresher reset
		d.resetAt = st.ResetAt
	}
	for _, k := range keys {
		now := d.clock.Now()
		due, ok := d.nextCheck[k]
		if !ok {
			due = now
			if img := st.Images[k]; img != nil {
				if !img.LastCheck.IsZero() {
					due = img.LastCheck.Add(d.jitter(cfg.CheckInterval.Duration))
				}
				if img.BackoffUntil.After(due) {
					due = img.BackoffUntil
				}
			}
			d.nextCheck[k] = due
		}
		if now.Before(due) {
			next = earliest(next, due)
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, time.Minute)
		digest, err := d.registry.Digest(cctx, refs[k])
		cancel()
		if ctx.Err() != nil {
			return time.Time{}
		}
		now = d.clock.Now()
		due = now.Add(d.jitter(cfg.CheckInterval.Duration))
		var changed bool
		var prev string
		var backoffUntil time.Time
		_, _ = d.store.Update(func(st *state.State) error {
			img := st.Image(k)
			img.LastCheck, img.LastUsed = now, now
			if err != nil {
				img.Failures++
				img.BackoffUntil = now.Add(d.backoff.Delay(img.Failures))
				img.LastError = err.Error()
				backoffUntil = img.BackoffUntil
				return nil
			}
			prev = img.RemoteDigest
			changed = img.Observe(digest, now)
			img.Failures, img.BackoffUntil, img.LastError = 0, time.Time{}, ""
			return nil
		})
		log := d.log.With("image", refs[k].Familiar())
		switch {
		case err != nil:
			if backoffUntil.After(due) {
				due = backoffUntil
			}
			log.Warn("registry check failed; nothing changes, backing off", "error", err, "next_check", due.Format(time.RFC3339))
		case changed && prev != "":
			log.Info("new digest on the registry", "digest", digest, "previous", prev, "projects", strings.Join(users[k], ","))
		case changed:
			log.Info("tracking image", "digest", digest, "projects", strings.Join(users[k], ","))
		default:
			log.Debug("registry digest unchanged", "digest", digest)
		}
		d.nextCheck[k] = due
		next = earliest(next, due)
	}
	return next
}

func (d *Daemon) jitter(interval time.Duration) time.Duration {
	return time.Duration(float64(interval) * (0.9 + 0.2*d.rand.Float64()))
}

func (d *Daemon) decide(world *World) (scheduler.Decision, error) {
	st, err := d.store.Read()
	if err != nil {
		return scheduler.Decision{}, err
	}
	sit := scheduler.Situation{Now: d.clock.Now(), Images: map[string]scheduler.ImageInfo{}, Bases: map[string]scheduler.Debounce{}}
	for k, li := range world.Images {
		info := scheduler.ImageInfo{Ref: k, LocalID: li.Content, LocalDigests: li.Digests}
		if img := st.Images[k]; img != nil {
			info.Debounce = img.Debounce
			info.BackoffUntil = img.PullBackoffUntil
			if img.BackoffUntil.After(info.BackoffUntil) {
				info.BackoffUntil = img.BackoffUntil
			}
		}
		sit.Images[k] = info
	}
	for _, mp := range world.Projects {
		if !mp.Eligible() {
			continue
		}
		pi := scheduler.ProjectInfo{Name: mp.Name(), Stable: mp.Settings.Stable, Window: mp.Settings.Window,
			Building: d.builder.Building() == mp.Name()}
		p := st.Projects[mp.Name()]
		if p != nil {
			if p.Phase == state.PhaseApplying {
				continue
			}
			pi.BackoffUntil = p.BackoffUntil
			pi.Building = pi.Building || !p.BuildStarted.IsZero()
		}
		for _, t := range mp.Tracked {
			pi.Services = append(pi.Services, scheduler.ServiceInfo{Service: t.Service, Ref: t.Ref.String(), ImageID: t.Content, ImageDigests: t.ImageDigests})
		}
		for _, b := range mp.Built {
			bi := &scheduler.BuildInfo{TagID: b.TagContent}
			if rec := p.BuildRecord(b.Service); rec != nil {
				bi.BuiltID, bi.BuiltFrom = rec.ImageID, rec.Bases
			}
			for _, ref := range b.Bases {
				k := ref.String()
				bi.Bases = append(bi.Bases, k)
				if img := st.Images[k]; img != nil {
					sit.Bases[k] = img.Debounce
				}
			}
			pi.Services = append(pi.Services, scheduler.ServiceInfo{Service: b.Service, Ref: b.Ref.String(), ImageID: b.Content, Build: bi})
		}
		sit.Projects = append(sit.Projects, pi)
	}
	return sit.Decide(), nil
}

// recordStatus: builds is Builder.Finished() from before world was discovered.
func (d *Daemon) recordStatus(world *World, dec scheduler.Decision, builds uint64) {
	now := d.clock.Now()
	var notes []func()
	_, err := d.store.Update(func(st *state.State) error {
		fresh := d.builder.Finished() == builds // else world predates a saved build
		seen := map[string]bool{}
		for _, mp := range world.Projects {
			name := mp.Name()
			seen[name] = true
			p := st.Project(name)
			if now.Sub(p.LastSeen) > time.Hour {
				p.LastSeen = now
			}
			p.Mode, p.Stable, p.Window, p.Skip = string(mp.Settings.Mode), config.FormatDuration(mp.Settings.Stable), mp.Settings.Window.String(), mp.Skip
			if fresh {
				recordBuilds(st, p, mp)
			}
			pd, ok := dec.Projects[name]
			if !ok {
				p.Outdated, p.Waiting, p.ReadyAt, p.NextWindow = nil, "", time.Time{}, time.Time{}
				if p.Phase == state.PhasePending {
					p.Phase = state.PhaseIdle
				}
				continue
			}
			if !slices.Equal(p.Outdated, pd.Outdated) && len(pd.Outdated) > 0 {
				readyAt, outdated := pd.ReadyAt, familiarList(pd.Outdated)
				notes = append(notes, func() {
					d.log.Info("project is pending", "project", name, "outdated", outdated, "ready_at", readyAt.Format(time.RFC3339))
				})
			}
			if p.Waiting != string(pd.Waiting) && pd.Waiting == scheduler.WaitWindow {
				next, window := pd.NextWindow, mp.Settings.Window.String()
				notes = append(notes, func() {
					d.log.Info("project is ready; waiting for its window", "project", name, "window", window, "next_window", next.Format(time.RFC3339))
				})
			}
			p.Outdated, p.Waiting, p.ReadyAt, p.NextWindow = pd.Outdated, string(pd.Waiting), pd.ReadyAt, pd.NextWindow
			switch {
			case p.Phase == state.PhaseApplying:
			// A failure stays visible until a redeploy succeeds or nothing is pending after the backoff.
			case p.Phase == state.PhaseFailed && (pd.Pending || p.TakenDown || now.Before(p.BackoffUntil)):
			case pd.Pending:
				p.Phase = state.PhasePending
			default:
				p.Phase = state.PhaseIdle
			}
		}
		for name, p := range st.Projects {
			if !seen[name] && !p.TakenDown && p.Phase != state.PhaseApplying && now.Sub(p.LastSeen) > 7*24*time.Hour {
				delete(st.Projects, name)
			}
		}
		users := imageUsers(world)
		for ref, img := range st.Images {
			img.Projects = users[ref]
			if img.Projects != nil {
				if now.Sub(img.LastUsed) > time.Hour {
					img.LastUsed = now
				}
			} else if now.Sub(img.LastUsed) > 24*time.Hour {
				delete(st.Images, ref)
			}
		}
		return nil
	})
	if err != nil {
		d.log.Error("saving state failed", "error", err)
		return
	}
	for _, n := range notes {
		n()
	}
}

// recordBuilds keeps a record per rebuilt service; an image refresher didn't build starts
// a new one from the base digests known now.
func recordBuilds(st *state.State, p *state.Project, mp *ManagedProject) {
	for _, b := range mp.Built {
		rec := p.Builds[b.Service]
		if rec == nil || (rec.ImageID != b.Content && rec.ImageID != b.TagContent) {
			rec = &state.Build{ImageID: b.Content}
			if p.Builds == nil {
				p.Builds = map[string]*state.Build{}
			}
			p.Builds[b.Service] = rec
		}
		bases := map[string]bool{}
		for _, ref := range b.Bases {
			k := ref.String()
			bases[k] = true
			if img := st.Images[k]; rec.Bases[k] == "" && img != nil && img.Known() {
				if rec.Bases == nil {
					rec.Bases = map[string]string{}
				}
				rec.Bases[k] = img.RemoteDigest
			}
		}
		maps.DeleteFunc(rec.Bases, func(k, _ string) bool { return !bases[k] })
	}
	maps.DeleteFunc(p.Builds, func(svc string, _ *state.Build) bool { return mp.Project.Service(svc) == nil })
	if len(p.Builds) == 0 {
		p.Builds = nil
	}
}

func imageUsers(world *World) map[string][]string {
	users := map[string][]string{}
	for _, mp := range world.Projects {
		for _, ref := range mp.Refs() {
			k := ref.String()
			if !slices.Contains(users[k], mp.Name()) {
				users[k] = append(users[k], mp.Name())
			}
		}
	}
	return users
}

func (d *Daemon) noteOnce(world *World) {
	once := func(key string, f func()) {
		if !d.logged[key] {
			d.logged[key] = true
			f()
		}
	}
	for _, mp := range world.Projects {
		name := mp.Name()
		for _, w := range mp.Project.Warnings {
			once("warn|"+name+"|"+w, func() { d.log.Warn(w, "project", name) })
		}
		if mp.Skip != "" {
			once("skip|"+name+"|"+mp.Skip, func() { d.log.Info("project not handled", "project", name, "reason", mp.Skip) })
			continue
		}
		for _, u := range mp.Untracked {
			once("untracked|"+name+"|"+u.Service+"|"+u.Image+"|"+u.Reason, func() {
				d.log.Info("image not tracked", "project", name, "service", u.Service, "image", u.Image, "reason", u.Reason)
			})
		}
		for _, b := range mp.Built {
			bases := make([]string, len(b.Bases))
			for i, ref := range b.Bases {
				bases[i] = ref.String()
			}
			attrs := []any{"project", name, "service", b.Service, "bases", familiarList(bases), "from", b.BasesFrom}
			if len(b.Skipped) > 0 {
				attrs = append(attrs, "not_watched", strings.Join(b.Skipped, ", "))
			}
			once("built|"+name+"|"+b.Service+"|"+strings.Join(bases, ",")+"|"+strings.Join(b.Skipped, ","), func() {
				d.log.Info("rebuilt when a base image changes", attrs...)
			})
		}
	}
}

func familiarList(refs []string) string {
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		if ref, err := registry.ParseReference(r); err == nil {
			out = append(out, ref.Familiar())
		} else {
			out = append(out, r)
		}
	}
	return strings.Join(out, ", ")
}
