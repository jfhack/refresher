package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jfhack/refresher/internal/compose"
	"github.com/jfhack/refresher/internal/config"
	"github.com/jfhack/refresher/internal/registry"
	"github.com/jfhack/refresher/internal/scheduler"
	"github.com/jfhack/refresher/internal/state"
)

func (a *App) cmdStatus(args []string) error {
	fs := a.newFlagSet("status")
	asJSON := fs.Bool("json", false, "print the state as JSON")
	if _, err := a.parse(fs, args); err != nil {
		return err
	}
	paths, err := a.paths()
	if err != nil {
		return err
	}
	st, path, err := readState(paths.StateDir)
	if err != nil {
		return err
	}
	now := time.Now()
	if *asJSON {
		out := struct {
			StateFile string       `json:"state_file"`
			Now       time.Time    `json:"now"`
			State     *state.State `json:"state"`
		}{path, now, st}
		enc := json.NewEncoder(a.stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	if st == nil {
		fmt.Fprintf(a.stdout, "No state yet at %s: the daemon hasn't run (or uses another --state-dir).\n", path)
		return nil
	}
	v := &statusView{w: a.stdout, now: now}
	v.render(st, path)
	return nil
}

type statusView struct {
	w   io.Writer
	now time.Time
}

func (v *statusView) when(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	t = t.Local()
	d := t.Sub(v.now)
	rel := ""
	switch span := relSpan(d.Abs()); {
	case span == "":
		rel = "now"
	case d > 0:
		rel = "in " + span
	default:
		rel = span + " ago"
	}
	return fmt.Sprintf("%s (%s)", t.Format("2006-01-02 15:04"), rel)
}

func relSpan(d time.Duration) string {
	const day = 24 * time.Hour
	if d = d.Round(time.Minute); d < day {
		if d == 0 {
			return ""
		}
		return config.FormatDuration(d)
	}
	d = d.Round(time.Hour)
	s := fmt.Sprintf("%dd", d/day)
	if h := (d % day) / time.Hour; h > 0 {
		s += fmt.Sprintf("%dh", h)
	}
	return s
}

func familiar(ref string) string {
	if r, err := registry.ParseReference(ref); err == nil {
		return r.Familiar()
	}
	return ref
}

func short(digestOrID string) string {
	algo, hex, ok := strings.Cut(digestOrID, ":")
	if !ok {
		algo, hex = "", digestOrID
	}
	if len(hex) > 12 {
		hex = hex[:12]
	}
	if algo == "" {
		return hex
	}
	return algo + ":" + hex
}

func (v *statusView) render(st *state.State, path string) {
	fmt.Fprintf(v.w, "State: %s, updated %s\n", path, v.when(st.UpdatedAt))

	fmt.Fprintf(v.w, "\nPROJECTS\n")
	if len(st.Projects) == 0 {
		fmt.Fprintf(v.w, "  none seen yet\n")
	}
	for _, name := range st.ProjectNames() {
		v.project(name, st.Projects[name], st)
	}

	fmt.Fprintf(v.w, "\nIMAGES\n")
	var unused []string
	for _, ref := range st.ImageRefs() {
		if img := st.Images[ref]; len(img.Projects) > 0 {
			v.image(ref, img)
		} else {
			unused = append(unused, familiar(ref))
		}
	}
	if len(unused) == len(st.Images) {
		fmt.Fprintf(v.w, "  none in use\n")
	}
	if len(unused) > 0 {
		fmt.Fprintf(v.w, "  no longer used, not checked: %s\n", strings.Join(unused, ", "))
	}
}

func (v *statusView) project(name string, p *state.Project, st *state.State) {
	fmt.Fprintf(v.w, "  %s: %s", name, p.Phase)
	switch {
	case p.Phase == state.PhaseApplying:
		fmt.Fprintf(v.w, ", redeploy in progress (or interrupted) since %s", v.when(p.LastAttempt))
	case p.Phase == state.PhaseFailed:
		fmt.Fprintf(v.w, ", %d failure(s), next attempt after %s", p.Failures, v.when(p.BackoffUntil))
		if p.TakenDown {
			fmt.Fprintf(v.w, "; services are DOWN, the saved plan will be retried")
		}
	case p.Phase == state.PhasePending:
		fmt.Fprintf(v.w, ", %s", v.waiting(p))
	}
	fmt.Fprintln(v.w)
	if !p.BuildStarted.IsZero() && p.Phase != state.PhasePending {
		fmt.Fprintf(v.w, "      building since %s\n", v.when(p.BuildStarted))
	}
	if p.Skip != "" {
		fmt.Fprintf(v.w, "      not handled: %s\n", p.Skip)
	}
	if p.Mode != "" {
		window := p.Window
		if window == "" {
			window = "any time"
		}
		fmt.Fprintf(v.w, "      mode %s, stable %s, window %s\n", p.Mode, p.Stable, window)
	}
	if len(p.Outdated) > 0 {
		var parts []string
		for _, ref := range p.Outdated {
			s := familiar(ref)
			if img := st.Images[ref]; img != nil {
				s += fmt.Sprintf(" (new digest %s since %s)", short(img.RemoteDigest), v.when(img.ChangedAt))
			} else {
				s += " (rebuilt, not deployed yet)"
			}
			parts = append(parts, s)
		}
		fmt.Fprintf(v.w, "      outdated: %s\n", strings.Join(parts, "; "))
	}
	if p.LastError != "" {
		fmt.Fprintf(v.w, "      last error: %s\n", p.LastError)
	}
	if p.BuildError != "" {
		fmt.Fprintf(v.w, "      build error: %s\n", p.BuildError)
	}
	for _, svc := range slices.Sorted(maps.Keys(p.Builds)) {
		var bases []string
		for _, ref := range sortedKeys(p.Builds[svc].Bases) {
			bases = append(bases, familiar(ref))
		}
		if len(bases) == 0 {
			bases = []string{"base image"}
		}
		fmt.Fprintf(v.w, "      %s is rebuilt on a new %s\n", svc, strings.Join(bases, " or "))
	}
	if p.Plan != nil {
		fmt.Fprintf(v.w, "      plan (cwd %s):\n", p.Plan.WorkingDir)
		steps := p.Plan.Steps()
		if p.Phase != state.PhaseApplying && p.TakenDown {
			steps = [][]string{p.Plan.UpArgs()}
		}
		for _, s := range steps {
			fmt.Fprintf(v.w, "        %s\n", compose.ShellQuote(s))
		}
	}
	if p.LastResult != "" {
		fmt.Fprintf(v.w, "      last redeploy: %s at %s", p.LastResult, v.when(p.LastAttempt))
		if !p.LastSuccess.IsZero() && p.LastResult != state.ResultSuccess {
			fmt.Fprintf(v.w, ", last success %s", v.when(p.LastSuccess))
		}
		fmt.Fprintln(v.w)
	}
	for _, ref := range sortedKeys(p.PreviousImages) {
		fmt.Fprintf(v.w, "      previous image of %s: %s  (rollback: docker tag %s %s, then docker compose ... up -d)\n",
			familiar(ref), p.PreviousImages[ref], short(p.PreviousImages[ref]), familiar(ref))
	}
}

func (v *statusView) waiting(p *state.Project) string {
	switch scheduler.Wait(p.Waiting) {
	case scheduler.WaitStable:
		return "waiting for the new digest to be stable until " + v.when(p.ReadyAt)
	case scheduler.WaitPull:
		return "waiting for the image pull"
	case scheduler.WaitBuild:
		if !p.BuildStarted.IsZero() {
			return "building since " + v.when(p.BuildStarted)
		}
		return "build due now (one build at a time)"
	case scheduler.WaitBackoff:
		return "in backoff until " + v.when(p.BackoffUntil)
	case scheduler.WaitWindow:
		return fmt.Sprintf("ready, waiting for its window %s (opens %s)", p.Window, v.when(p.NextWindow))
	}
	return "redeploy due now"
}

func (v *statusView) image(ref string, img *state.Image) {
	fmt.Fprintf(v.w, "  %s\n", familiar(ref))
	if img.Known() {
		fmt.Fprintf(v.w, "      remote %s, unchanged since %s\n", short(img.RemoteDigest), v.when(img.ChangedAt))
	} else {
		fmt.Fprintf(v.w, "      remote digest not known yet\n")
	}
	if img.PulledDigest != "" {
		fmt.Fprintf(v.w, "      last pulled %s\n", short(img.PulledDigest))
	}
	fmt.Fprintf(v.w, "      last check %s, used by %s\n", v.when(img.LastCheck), strings.Join(img.Projects, ", "))
	if img.LastError != "" {
		fmt.Fprintf(v.w, "      registry error (%d in a row): %s; next check after %s\n", img.Failures, img.LastError, v.when(img.BackoffUntil))
	}
	if img.PullError != "" {
		fmt.Fprintf(v.w, "      pull error (%d in a row): %s; next pull after %s\n", img.PullFailures, img.PullError, v.when(img.PullBackoffUntil))
	}
}

func sortedKeys(m map[string]string) []string { return slices.Sorted(maps.Keys(m)) }
