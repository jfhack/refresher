package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jfhack/refresher/internal/state"
)

func (a *App) cmdReset(args []string) error {
	fs := a.newFlagSet("reset")
	yes := fs.Bool("yes", false, "don't ask for confirmation")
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
	if st == nil {
		fmt.Fprintf(a.stdout, "No state at %s; nothing to reset.\n", path)
		return nil
	}
	if !*yes {
		fmt.Fprintf(a.stdout, "Forget the timers, failures and rollback image IDs in %s (%d image(s), %d project(s))?\n"+
			"The configuration is kept. [y/N] ", path, len(st.Images), len(st.Projects))
		answer, _ := bufio.NewReader(a.stdin).ReadString('\n')
		if ans := strings.ToLower(strings.TrimSpace(answer)); ans != "y" && ans != "yes" {
			return &exitError{code: 1, err: errors.New("not confirmed; nothing changed (--yes skips the question)")}
		}
	}

	store, err := state.NewStore(paths.StateDir, nil)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	release, err := store.LockApply(ctx, func() {
		fmt.Fprintln(a.stderr, "refresher reset: waiting for a running pull/redeploy to finish...")
	})
	if err != nil {
		return err
	}
	defer release()

	var images, projects int
	var kept, untracked []string
	if _, err := store.Update(func(st *state.State) error {
		images, projects = len(st.Images), len(st.Projects)
		for _, name := range st.ProjectNames() {
			p := st.Projects[name]
			if p.NeedsPlan() {
				continue
			}
			for _, ref := range sortedKeys(p.PreviousImages) {
				untracked = append(untracked, fmt.Sprintf("%s (%s in %s)", short(p.PreviousImages[ref]), familiar(ref), name))
			}
		}
		kept = st.Reset(time.Now())
		return nil
	}); err != nil {
		return err
	}

	fmt.Fprintf(a.stdout, "Reset %s: forgot %d image(s) and %d project(s).\n", path, images, projects-len(kept))
	for _, name := range kept {
		fmt.Fprintf(a.stdout, "Kept %s: its services are down or a redeploy was cut short, and its saved plan is still needed.\n", name)
	}
	if len(untracked) > 0 {
		fmt.Fprintf(a.stdout, "Previous images are no longer tracked for rollback; remove them by hand if unneeded: %s\n", strings.Join(untracked, ", "))
	}
	fmt.Fprintln(a.stdout, "A running daemon starts over on its next cycle.")
	return nil
}
