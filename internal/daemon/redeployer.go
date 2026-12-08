package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/jfhack/refresher/internal/compose"
	"github.com/jfhack/refresher/internal/config"
	"github.com/jfhack/refresher/internal/dockerapi"
	"github.com/jfhack/refresher/internal/scheduler"
	"github.com/jfhack/refresher/internal/state"
)

type Target struct {
	Plan      compose.Plan
	Replacing map[string]string
}

func TargetFor(mp *ManagedProject) Target {
	t := Target{Plan: mp.Plan(), Replacing: map[string]string{}}
	for _, ts := range mp.Tracked {
		if _, ok := t.Replacing[ts.Ref.String()]; !ok {
			t.Replacing[ts.Ref.String()] = ts.ImageID
		}
	}
	for _, b := range mp.Built {
		if _, ok := t.Replacing[b.Ref.String()]; !ok {
			t.Replacing[b.Ref.String()] = b.ImageID
		}
	}
	return t
}

var errVerifyInterrupted = errors.New("verification interrupted by shutdown")

// Redeployer: the caller must hold apply.lock.
type Redeployer struct {
	api       DockerAPI
	inventory *Inventory
	cmds      Commands
	store     *state.Store
	janitor   *Janitor
	log       *slog.Logger
	clock     scheduler.Clock
	backoff   scheduler.Backoff
	pollEvery time.Duration
}

func NewRedeployer(api DockerAPI, inv *Inventory, cmds Commands, store *state.Store, janitor *Janitor, log *slog.Logger, clock scheduler.Clock) *Redeployer {
	return &Redeployer{api: api, inventory: inv, cmds: cmds, store: store, janitor: janitor, log: log, clock: clock,
		backoff: scheduler.DefaultBackoff(), pollEvery: 2 * time.Second}
}

// Apply: a started compose command runs to completion even if ctx is cancelled.
func (r *Redeployer) Apply(ctx context.Context, cfg *config.Config, t Target, reason string) error {
	plan := t.Plan
	log := r.log.With("project", plan.Project)
	log.Info("redeploy starting", "reason", reason, "mode", plan.Mode, "services", strings.Join(plan.Services, ","))
	work := context.WithoutCancel(ctx)

	warnings, err := r.cmds.Preflight(work, plan, cfg.CommandTimeout.Duration)
	for _, w := range warnings {
		log.Warn("compose: " + w)
	}
	if err != nil {
		return r.fail(plan, state.ResultSkipped, "pre-flight failed, nothing was changed: "+err.Error())
	}

	if _, err := r.store.Update(func(st *state.State) error {
		p := st.Project(plan.Project)
		p.Phase = state.PhaseApplying
		p.Plan = &plan
		p.Services = plan.Services
		p.ReplacingImages = t.Replacing
		p.LastAttempt = r.clock.Now()
		if plan.Mode == compose.ModeFull {
			p.TakenDown = true
		}
		return nil
	}); err != nil {
		return fmt.Errorf("saving the plan before redeploying: %w", err)
	}

	if plan.Mode == compose.ModeFull {
		if err := r.run(work, cfg, plan, plan.DownArgs()); err != nil {
			return r.fail(plan, state.ResultFailed, "down: "+err.Error())
		}
	}
	return r.finish(ctx, cfg, plan, log)
}

func (r *Redeployer) Recover(ctx context.Context, cfg *config.Config, project, why string) error {
	st, err := r.store.Read()
	if err != nil {
		return err
	}
	p := st.Projects[project]
	if p == nil || p.Plan == nil {
		return fmt.Errorf("project %s has no saved plan", project)
	}
	plan := *p.Plan
	log := r.log.With("project", project)
	log.Warn("finishing redeploy from the saved plan", "why", why, "services", strings.Join(plan.Services, ","))
	if _, err := r.store.Update(func(st *state.State) error {
		p := st.Project(project)
		p.Phase = state.PhaseApplying
		p.LastAttempt = r.clock.Now()
		return nil
	}); err != nil {
		return err
	}
	return r.finish(ctx, cfg, plan, log)
}

func (r *Redeployer) finish(ctx context.Context, cfg *config.Config, plan compose.Plan, log *slog.Logger) error {
	work := context.WithoutCancel(ctx)
	if err := r.run(work, cfg, plan, plan.UpArgs()); err != nil {
		return r.fail(plan, state.ResultFailed, "up: "+err.Error())
	}
	err := r.verify(ctx, cfg, plan)
	if errors.Is(err, errVerifyInterrupted) {
		log.Warn("compose up finished; verification was cut short by shutdown")
		_, _ = r.store.Update(func(st *state.State) error {
			p := st.Project(plan.Project)
			p.Phase, p.TakenDown, p.LastResult, p.LastError = state.PhaseIdle, false, state.ResultSuccess, "applied; not verified (shutdown)"
			return nil
		})
		return nil
	}
	if err != nil {
		return r.fail(plan, state.ResultFailed, "verification: "+err.Error())
	}
	return r.succeed(work, cfg, plan, log)
}

func (r *Redeployer) run(ctx context.Context, cfg *config.Config, plan compose.Plan, argv []string) error {
	r.log.Info("running", "project", plan.Project, "cmd", compose.ShellQuote(argv), "dir", plan.WorkingDir)
	_, err := r.cmds.Run(ctx, argv, compose.RunOptions{
		Dir: plan.WorkingDir, Timeout: cfg.CommandTimeout.Duration, Attrs: []any{"project", plan.Project},
	})
	return err
}

func (r *Redeployer) fail(plan compose.Plan, result, msg string) error {
	now := r.clock.Now()
	var delay time.Duration
	_, _ = r.store.Update(func(st *state.State) error {
		p := st.Project(plan.Project)
		p.Phase = state.PhaseFailed
		p.Plan = &plan
		p.Services = plan.Services
		p.LastResult, p.LastError = result, msg
		p.LastAttempt = now
		p.Failures++
		delay = r.backoff.Delay(p.Failures)
		p.BackoffUntil = now.Add(delay)
		return nil
	})
	r.log.Error("redeploy failed", "project", plan.Project, "result", result, "error", msg, "retry_in", config.FormatDuration(delay))
	return errors.New(msg)
}

func (r *Redeployer) succeed(ctx context.Context, cfg *config.Config, plan compose.Plan, log *slog.Logger) error {
	st, err := r.store.Read()
	if err != nil {
		return err
	}
	newIDs := map[string]string{}
	if p := st.Projects[plan.Project]; p != nil {
		for ref, oldID := range p.ReplacingImages {
			img, err := r.api.InspectImage(ctx, ref)
			if err != nil {
				continue
			}
			old, err := r.api.InspectImage(ctx, oldID)
			switch {
			case dockerapi.IsNotFound(err):
				continue // the containerd image store deletes a build's old image: nothing to keep or remove
			case err == nil && img.Contains(old.ContentID()):
				continue // the same image under another index: nothing was replaced
			}
			newIDs[ref] = img.ID
		}
	}
	var remove []string
	now := r.clock.Now()
	_, err = r.store.Update(func(st *state.State) error {
		p := st.Project(plan.Project)
		p.Phase, p.Plan, p.TakenDown = state.PhaseIdle, nil, false
		p.LastResult, p.LastError = state.ResultSuccess, ""
		p.Failures, p.BackoffUntil = 0, time.Time{}
		p.LastSuccess, p.Outdated, p.Waiting = now, nil, ""
		for ref, oldID := range p.ReplacingImages {
			newID := newIDs[ref]
			if oldID == "" || newID == "" || oldID == newID {
				continue
			}
			if cfg.KeepPreviousImage {
				if p.PreviousImages == nil {
					p.PreviousImages = map[string]string{}
				}
				if prev := p.PreviousImages[ref]; prev != "" && prev != oldID && prev != newID {
					remove = append(remove, prev)
				}
				p.PreviousImages[ref] = oldID
			} else {
				delete(p.PreviousImages, ref)
				remove = append(remove, oldID)
			}
		}
		p.ReplacingImages = nil
		return nil
	})
	if err != nil {
		return err
	}
	log.Info("redeploy succeeded", "services", strings.Join(plan.Services, ","))
	sort.Strings(remove)
	for _, id := range remove {
		r.janitor.RemoveIfUnused(ctx, id, "replaced by a redeploy of "+plan.Project)
	}
	return nil
}

func (r *Redeployer) verify(ctx context.Context, cfg *config.Config, plan compose.Plan) error {
	deadline := time.Now().Add(cfg.VerifyTimeout.Duration)
	for {
		problems, err := r.verifyOnce(context.WithoutCancel(ctx), plan)
		if err == nil && len(problems) == 0 {
			return nil
		}
		if err != nil {
			problems = append(problems, err.Error())
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("after %s: %s", config.FormatDuration(cfg.VerifyTimeout.Duration), strings.Join(problems, "; "))
		}
		select {
		case <-ctx.Done():
			return errVerifyInterrupted
		case <-time.After(r.pollEvery):
		}
	}
}

func (r *Redeployer) verifyOnce(ctx context.Context, plan compose.Plan) ([]string, error) {
	containers, err := r.inventory.ProjectContainers(ctx, plan.Project)
	if err != nil {
		return nil, err
	}
	byService := map[string][]dockerapi.ContainerJSON{}
	for _, c := range containers {
		svc := c.Config.Labels[compose.LabelService]
		byService[svc] = append(byService[svc], c)
	}
	images := map[string]*dockerapi.ImageInspect{}
	imageOf := func(name string) *dockerapi.ImageInspect {
		if img, ok := images[name]; ok {
			return img
		}
		var found *dockerapi.ImageInspect
		if img, err := r.api.InspectImage(ctx, name); err == nil {
			found = &img
		}
		images[name] = found
		return found
	}
	var problems []string
	for _, svc := range plan.Services {
		var running []dockerapi.ContainerJSON
		for _, c := range byService[svc] {
			if c.State.Running {
				running = append(running, c)
			}
		}
		if len(running) == 0 {
			problems = append(problems, svc+": no running container")
			continue
		}
		for _, c := range running {
			// compose leaves a container that runs the same platform image as is
			if want := imageOf(c.Config.Image); want != nil && c.Image != want.ID && !want.Contains(c.ImageContent()) {
				problems = append(problems, fmt.Sprintf("%s: runs %s, expected %s", svc, shortID(c.ImageContent()), shortID(want.ContentID())))
			}
			if h := c.HealthStatus(); h != "" && h != "healthy" {
				problems = append(problems, fmt.Sprintf("%s: health is %s", svc, h))
			}
		}
	}
	return problems, nil
}

func shortID(id string) string {
	s := strings.TrimPrefix(id, "sha256:")
	if len(s) > 12 {
		s = s[:12]
	}
	return s
}
