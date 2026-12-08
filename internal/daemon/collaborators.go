package daemon

import (
	"context"
	"log/slog"
	"time"

	"github.com/jfhack/refresher/internal/compose"
	"github.com/jfhack/refresher/internal/dockerapi"
	"github.com/jfhack/refresher/internal/registry"
	"github.com/jfhack/refresher/internal/state"
)

type Commands interface {
	Run(ctx context.Context, argv []string, opts compose.RunOptions) (compose.Result, error)
	Preflight(ctx context.Context, p compose.Plan, timeout time.Duration) ([]string, error)
}

type Registry interface {
	Digest(ctx context.Context, ref registry.Reference) (string, error)
}

type Janitor struct {
	api   DockerAPI
	store *state.Store
	log   *slog.Logger
}

func NewJanitor(api DockerAPI, store *state.Store, log *slog.Logger) *Janitor {
	return &Janitor{api: api, store: store, log: log}
}

func (j *Janitor) RemoveIfUnused(ctx context.Context, id, why string) bool {
	if id == "" {
		return false
	}
	log := j.log.With("image_id", id, "why", why)
	containers, err := j.api.ListContainers(ctx, true)
	if err != nil {
		log.Warn("not removing image: listing containers failed", "error", err)
		return false
	}
	for _, c := range containers {
		if c.ImageID == id {
			log.Debug("keeping image: a container uses it", "container", c.ID)
			return false
		}
	}
	if st, err := j.store.Read(); err != nil || st.IsPreviousImage(id) {
		log.Debug("keeping image: kept for rollback (or state unreadable)", "error", err)
		return false
	}
	img, err := j.api.InspectImage(ctx, id)
	if dockerapi.IsNotFound(err) {
		return false
	}
	if err != nil {
		log.Warn("not removing image: inspect failed", "error", err)
		return false
	}
	if len(img.RepoTags) > 0 {
		log.Debug("keeping image: still tagged", "tags", img.RepoTags)
		return false
	}
	switch err := j.api.RemoveImage(ctx, id); {
	case err == nil:
		log.Info("removed image")
		return true
	case dockerapi.IsConflict(err), dockerapi.IsNotFound(err):
		log.Debug("image not removed", "error", err)
	default:
		log.Warn("removing image failed", "error", err)
	}
	return false
}
