package main

import (
	"context"
	"fmt"
	"os/signal"
	"syscall"

	"github.com/jfhack/refresher/internal/compose"
	"github.com/jfhack/refresher/internal/daemon"
)

func (a *App) cmdApply(args []string) error {
	fs := a.newFlagSet("apply")
	pull := fs.Bool("pull", false, "pull the project's tracked images first")
	build := fs.Bool("build", false, "rebuild the services refresher rebuilds first (docker compose build --pull)")
	pos, err := a.parse(fs, args, "project")
	if err != nil {
		return err
	}
	name := pos[0]
	d, err := a.newDeps()
	if err != nil {
		return err
	}
	store, err := d.store()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	release, err := store.LockApply(ctx, func() {
		fmt.Fprintln(a.stderr, "refresher apply: waiting for a running pull/redeploy to finish...")
	})
	if err != nil {
		return err
	}
	defer release()

	rd, puller, builder := d.redeployer(store)
	projects, err := d.inventory.Projects(ctx)
	if err != nil {
		return err
	}
	world, err := d.resolver().Resolve(ctx, projects)
	if err != nil {
		return err
	}
	mp := world.Project(name)
	if mp == nil {
		// No containers: a full-mode redeploy may have left a saved plan.
		st, err := store.Read()
		if err != nil {
			return err
		}
		if p := st.Projects[name]; p != nil && p.NeedsPlan() {
			return rd.Recover(ctx, d.cfg, name, "refresher apply: the project has no containers; using the saved plan")
		}
		return fmt.Errorf("project %q not found: no container has the label %s=%s", name, compose.LabelProject, name)
	}
	switch {
	case mp.Managed && mp.Skip != "":
		return fmt.Errorf("can't redeploy %s: %s", name, mp.Skip)
	case !mp.Managed:
		d.log.Warn("project is not managed by refresher; applying anyway because you asked", "project", name, "reason", mp.Skip)
		if len(mp.Project.RunningServices()) == 0 {
			return fmt.Errorf("can't redeploy %s: no running services", name)
		}
	}
	if *build {
		if len(mp.Built) == 0 {
			return fmt.Errorf("--build: refresher rebuilds no service of %s (see the label %s, or rebuild = true)", name, compose.LabelRebuild)
		}
		st, err := store.Read()
		if err != nil {
			return err
		}
		if p := st.Projects[name]; p != nil && !p.BuildStarted.IsZero() {
			return fmt.Errorf("--build: the daemon is building %s (since %s); try again when it's done", name, p.BuildStarted.Local().Format("15:04"))
		}
		if err := builder.Build(ctx, daemon.BuildJobFor(mp, nil, st, "refresher apply --build")); err != nil {
			return err
		}
	}
	if *pull {
		if len(mp.Tracked) == 0 {
			d.log.Warn("--pull: the project has no tracked images", "project", name)
		}
		for _, t := range mp.Tracked {
			if err := puller.Pull(ctx, d.cfg, t.Ref); err != nil {
				return err
			}
		}
	}
	if err := rd.Apply(ctx, d.cfg, daemon.TargetFor(mp), "refresher apply"); err != nil {
		return err
	}
	return nil
}
