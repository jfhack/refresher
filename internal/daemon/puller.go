package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jfhack/refresher/internal/compose"
	"github.com/jfhack/refresher/internal/config"
	"github.com/jfhack/refresher/internal/dockerapi"
	"github.com/jfhack/refresher/internal/registry"
	"github.com/jfhack/refresher/internal/scheduler"
	"github.com/jfhack/refresher/internal/state"
)

type Puller struct {
	api     DockerAPI
	cmds    Commands
	store   *state.Store
	janitor *Janitor
	log     *slog.Logger
	clock   scheduler.Clock
	backoff scheduler.Backoff
}

func NewPuller(api DockerAPI, cmds Commands, store *state.Store, janitor *Janitor, log *slog.Logger, clock scheduler.Clock) *Puller {
	return &Puller{api: api, cmds: cmds, store: store, janitor: janitor, log: log, clock: clock, backoff: scheduler.DefaultBackoff()}
}

func (p *Puller) Pull(ctx context.Context, cfg *config.Config, ref registry.Reference) error {
	work := context.WithoutCancel(ctx)
	before := p.localID(work, ref)
	argv := []string{"docker", "pull", ref.String()}
	log := p.log.With("image", ref.Familiar())
	log.Info("pulling", "cmd", compose.ShellQuote(argv))
	_, err := p.cmds.Run(work, argv, compose.RunOptions{Timeout: cfg.CommandTimeout.Duration, Capture: true, Silent: true, Attrs: []any{"image", ref.Familiar()}})
	now := p.clock.Now()
	if err != nil {
		var delay string
		_, _ = p.store.Update(func(st *state.State) error {
			img := st.Image(ref.String())
			img.PullFailures++
			d := p.backoff.Delay(img.PullFailures)
			img.PullBackoffUntil = now.Add(d)
			img.PullError = err.Error()
			delay = config.FormatDuration(d)
			return nil
		})
		log.Error("pull failed", "error", err, "retry_in", delay)
		return fmt.Errorf("docker pull %s: %w", ref.Familiar(), err)
	}
	after, err := p.api.InspectImage(work, ref.String())
	if err != nil {
		return fmt.Errorf("inspecting %s after pull: %w", ref.Familiar(), err)
	}
	digests := ref.DigestsFor(after.RepoDigests)
	_, _ = p.store.Update(func(st *state.State) error {
		img := st.Image(ref.String())
		img.PulledDigest = ""
		for _, d := range digests {
			if d == img.RemoteDigest || img.PulledDigest == "" {
				img.PulledDigest = d
			}
		}
		img.PullFailures, img.PullBackoffUntil, img.PullError = 0, time.Time{}, ""
		return nil
	})
	log.Info("pulled", "image_id", after.ID, "digests", digests)
	if before != "" && before != after.ID {
		p.janitor.RemoveIfUnused(work, before, "superseded by a newer pull of "+ref.Familiar())
	}
	return nil
}

func (p *Puller) localID(ctx context.Context, ref registry.Reference) string {
	img, err := p.api.InspectImage(ctx, ref.String())
	if err != nil {
		if !dockerapi.IsNotFound(err) {
			p.log.Debug("inspecting local image failed", "image", ref.Familiar(), "error", err)
		}
		return ""
	}
	return img.ID
}
