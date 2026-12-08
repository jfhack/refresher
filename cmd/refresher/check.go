package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jfhack/refresher/internal/compose"
	"github.com/jfhack/refresher/internal/config"
	"github.com/jfhack/refresher/internal/daemon"
	"github.com/jfhack/refresher/internal/registry"
	"github.com/jfhack/refresher/internal/scheduler"
	"github.com/jfhack/refresher/internal/state"
)

type checkReport struct {
	w        io.Writer
	problems []string
}

func (r *checkReport) section(title string) { fmt.Fprintf(r.w, "\n%s\n", title) }

func (r *checkReport) problem(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	r.problems = append(r.problems, msg)
	fmt.Fprintf(r.w, "  ✗ %s\n", msg)
}

func (r *checkReport) ok(format string, args ...any) {
	fmt.Fprintf(r.w, "  ✓ %s\n", fmt.Sprintf(format, args...))
}

func (a *App) cmdCheck(args []string) error {
	pos, err := a.parse(a.newFlagSet("check"), args, "project")
	if err != nil {
		return err
	}
	name := pos[0]
	d, err := a.newDeps()
	if err != nil {
		return err
	}
	ctx := context.Background()
	projects, err := d.inventory.Projects(ctx)
	if err != nil {
		return err
	}
	world, err := d.resolver().Resolve(ctx, projects)
	if err != nil {
		return err
	}
	rep := &checkReport{w: a.stdout}
	mp := world.Project(name)
	if mp == nil {
		return &exitError{code: 1, err: fmt.Errorf("project %q not found: no container has the label %s=%s", name, compose.LabelProject, name)}
	}
	a.printProject(rep, mp)
	plan := mp.Plan()
	st, _, err := readState(d.paths.StateDir)
	if err != nil {
		fmt.Fprintf(a.stderr, "refresher check: state unreadable, pending state not shown: %v\n", err)
	}
	a.printPending(rep, mp, world, st)
	a.printCommands(rep, mp, plan)
	a.runComposeConfig(ctx, rep, d, plan)

	fmt.Fprintln(a.stdout)
	if len(rep.problems) > 0 {
		fmt.Fprintf(a.stdout, "Result: refresher can't redeploy %s:\n", name)
		for _, p := range rep.problems {
			fmt.Fprintf(a.stdout, "  - %s\n", p)
		}
		return &exitError{code: 1, err: errors.New("")}
	}
	if !mp.Managed {
		fmt.Fprintf(a.stdout, "Result: the commands work, but refresher doesn't manage %s (%s).\n", name, mp.Skip)
		return nil
	}
	fmt.Fprintf(a.stdout, "Result: OK, %s can be redeployed.\n", name)
	return nil
}

func (a *App) printProject(rep *checkReport, mp *daemon.ManagedProject) {
	p := mp.Project
	fmt.Fprintf(rep.w, "Project %s\n", p.Name)
	tw := tabwriter.NewWriter(rep.w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "  working dir:\t%s\n", p.WorkingDir)
	for i, f := range p.ConfigFiles {
		fmt.Fprintf(tw, "  %s\t%s\n", map[bool]string{true: "compose files:", false: ""}[i == 0], f)
	}
	for i, f := range p.EnvFiles {
		fmt.Fprintf(tw, "  %s\t%s\n", map[bool]string{true: "env files:", false: ""}[i == 0], f)
	}
	s := mp.Settings
	fmt.Fprintf(tw, "  mode:\t%s\t(from %s)\n", s.Mode, s.ModeFrom)
	fmt.Fprintf(tw, "  stable:\t%s\t(from %s)\n", config.FormatDuration(s.Stable), s.StableFrom)
	fmt.Fprintf(tw, "  window:\t%s\t(from %s)\n", s.Window.Describe(), s.WindowFrom)
	tw.Flush()
	for _, w := range p.Warnings {
		fmt.Fprintf(rep.w, "  ! %s\n", w)
	}

	rep.section("Managed")
	switch {
	case !mp.Managed:
		fmt.Fprintf(rep.w, "  no: %s (`refresher apply %s` still works)\n", mp.Skip, p.Name)
	case mp.Skip != "":
		rep.problem("%s", mp.Skip)
	default:
		rep.ok("yes")
	}

	rep.section("Services")
	tw = tabwriter.NewWriter(rep.w, 0, 0, 2, ' ', 0)
	for _, t := range mp.Tracked {
		fmt.Fprintf(tw, "  %s\t%s\ttracked as %s\n", t.Service, t.ContainerName, t.Ref)
	}
	for _, b := range mp.Built {
		fmt.Fprintf(tw, "  %s\t%s\trebuilt on a new %s (from the %s)\n", b.Service, b.ContainerName, refList(b.Bases), b.BasesFrom)
		if len(b.Skipped) > 0 {
			fmt.Fprintf(tw, "  \t\tnot watched: %s\n", strings.Join(b.Skipped, ", "))
		}
	}
	for _, u := range mp.Untracked {
		fmt.Fprintf(tw, "  %s\t%s\tnot tracked: %s\n", u.Service, u.Image, u.Reason)
	}
	tw.Flush()
}

func (a *App) printCommands(rep *checkReport, mp *daemon.ManagedProject, plan compose.Plan) {
	rep.section(fmt.Sprintf("Redeploy commands (%s mode, run in %s)", plan.Mode, plan.WorkingDir))
	if svcs := mp.BuiltServices(); len(svcs) > 0 {
		fmt.Fprintf(rep.w, "  %s  # first, when a base image changes (timeout %s)\n", compose.ShellQuote(plan.BuildArgs(svcs)), config.FormatDuration(mp.Settings.BuildTimeout))
	}
	for _, step := range plan.Steps() {
		fmt.Fprintf(rep.w, "  %s\n", compose.ShellQuote(step))
	}
}

func (a *App) runComposeConfig(ctx context.Context, rep *checkReport, d *deps, plan compose.Plan) {
	rep.section("Pre-flight")
	if err := d.runner.CheckFiles(plan); err != nil {
		rep.problem("%v", err)
		return
	}
	rep.ok("working directory, compose files and env files exist")

	argv := plan.ConfigArgs(false)
	rep.section("$ " + compose.ShellQuote(argv))
	res, err := d.runner.Run(ctx, argv, compose.RunOptions{Dir: plan.WorkingDir, Timeout: d.cfg.CommandTimeout.Duration, Capture: true, Silent: true})
	for _, line := range strings.Split(strings.TrimRight(res.Stdout, "\n"), "\n") {
		fmt.Fprintf(rep.w, "  %s\n", line)
	}
	for _, w := range compose.UnsetVariableWarnings(res.Stderr) {
		fmt.Fprintf(rep.w, "  ! %s\n", w)
	}
	if err != nil {
		rep.problem("docker compose config failed: %v", err)
	}
}

func (a *App) printPending(rep *checkReport, mp *daemon.ManagedProject, world *daemon.World, st *state.State) {
	rep.section("Pending")
	if st == nil {
		fmt.Fprintf(rep.w, "  no state yet (the daemon hasn't run with this --state-dir)\n")
	}
	tw := tabwriter.NewWriter(rep.w, 0, 0, 2, ' ', 0)
	for _, t := range mp.Tracked {
		key := t.Ref.String()
		local := world.Images[key]
		info := scheduler.ImageInfo{Ref: key}
		if local != nil {
			info.LocalID, info.LocalDigests = local.Content, local.Digests
		}
		if st != nil {
			if img := st.Images[key]; img != nil {
				info.Debounce = img.Debounce
			}
		}
		verdict := "up to date"
		switch {
		case !info.Known():
			verdict = "registry not checked yet"
		case scheduler.Outdated(scheduler.ServiceInfo{Service: t.Service, Ref: key, ImageID: t.Content, ImageDigests: t.ImageDigests}, info):
			verdict = fmt.Sprintf("OUTDATED: remote %s since %s, stable after %s",
				short(info.RemoteDigest), info.ChangedAt.Local().Format("2006-01-02 15:04"),
				info.StableAt(mp.Settings.Stable).Local().Format("2006-01-02 15:04"))
			if !info.Pulled() {
				verdict += ", not pulled yet"
			}
		}
		fmt.Fprintf(tw, "  %s\t%s\truns %s\t%s\n", t.Service, t.Ref.Familiar(), short(t.ImageID), verdict)
	}
	for _, b := range mp.Built {
		fmt.Fprintf(tw, "  %s\t%s\truns %s\t%s\n", b.Service, b.Ref.Familiar(), short(b.ImageID), buildVerdict(b, mp, st))
	}
	tw.Flush()
	if st == nil {
		return
	}
	if p := st.Projects[mp.Name()]; p != nil {
		fmt.Fprintf(rep.w, "  phase: %s", p.Phase)
		if p.Waiting != "" {
			fmt.Fprintf(rep.w, ", waiting for %s", p.Waiting)
		}
		if !p.NextWindow.IsZero() {
			fmt.Fprintf(rep.w, " (window opens %s)", p.NextWindow.Local().Format("2006-01-02 15:04"))
		}
		if p.Phase == state.PhaseFailed {
			fmt.Fprintf(rep.w, ", backoff until %s", p.BackoffUntil.Local().Format("2006-01-02 15:04"))
		}
		fmt.Fprintln(rep.w)
		if p.LastError != "" {
			fmt.Fprintf(rep.w, "  last error: %s\n", p.LastError)
		}
	}
}

func buildVerdict(b daemon.BuiltService, mp *daemon.ManagedProject, st *state.State) string {
	if st == nil {
		return "base digests not noted yet"
	}
	rec := st.Projects[mp.Name()].BuildRecord(b.Service)
	if rec == nil {
		return "base digests not noted yet (on the daemon's next check)"
	}
	info := &scheduler.BuildInfo{TagID: b.TagContent, BuiltID: rec.ImageID, BuiltFrom: rec.Bases}
	bases := map[string]scheduler.Debounce{}
	for _, ref := range b.Bases {
		k := ref.String()
		info.Bases = append(info.Bases, k)
		if img := st.Images[k]; img != nil {
			bases[k] = img.Debounce
		}
	}
	changed, deploy := scheduler.BuildOutdated(scheduler.ServiceInfo{Service: b.Service, Ref: b.Ref.String(), ImageID: b.Content, Build: info}, bases)
	switch {
	case deploy:
		return fmt.Sprintf("OUTDATED: rebuilt as %s, not deployed yet", short(b.TagID))
	case len(changed) > 0:
		var parts []string
		var ready time.Time
		for _, ref := range changed {
			d := bases[ref]
			parts = append(parts, fmt.Sprintf("%s has digest %s since %s", familiar(ref), short(d.RemoteDigest), d.ChangedAt.Local().Format("2006-01-02 15:04")))
			if at := d.StableAt(mp.Settings.Stable); at.After(ready) {
				ready = at
			}
		}
		return fmt.Sprintf("OUTDATED: %s; rebuild after %s", strings.Join(parts, ", "), ready.Local().Format("2006-01-02 15:04"))
	case rec.ImageID != b.Content:
		return "rebuilt by hand; the daemon takes it as up to date"
	}
	return "up to date"
}

func refList(refs []registry.Reference) string {
	out := make([]string, len(refs))
	for i, r := range refs {
		out[i] = r.Familiar()
	}
	return strings.Join(out, " or ")
}
