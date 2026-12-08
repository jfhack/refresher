package daemon

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jfhack/refresher/internal/compose"
	"github.com/jfhack/refresher/internal/dockerapi"
)

type DockerAPI interface {
	Ping(ctx context.Context) error
	Info(ctx context.Context) (dockerapi.Info, error)
	ListContainers(ctx context.Context, all bool, labels ...string) ([]dockerapi.ContainerSummary, error)
	InspectContainer(ctx context.Context, id string) (dockerapi.ContainerJSON, error)
	InspectImage(ctx context.Context, nameOrID string) (dockerapi.ImageInspect, error)
	RemoveImage(ctx context.Context, id string) error
}

type Inventory struct {
	api DockerAPI

	mu    sync.Mutex
	cache map[string]containerStatic
}

type containerStatic struct {
	imageRef string
	created  time.Time
	name     string
}

func NewInventory(api DockerAPI) *Inventory {
	return &Inventory{api: api, cache: map[string]containerStatic{}}
}

func (inv *Inventory) Containers(ctx context.Context) ([]compose.Container, error) {
	list, err := inv.api.ListContainers(ctx, true, compose.LabelProject)
	if err != nil {
		return nil, err
	}
	inv.mu.Lock()
	defer inv.mu.Unlock()
	seen := map[string]bool{}
	out := make([]compose.Container, 0, len(list))
	for _, s := range list {
		seen[s.ID] = true
		st, ok := inv.cache[s.ID]
		if !ok {
			// The list's Image becomes an ID once the tag moves; inspect has the reference.
			cj, err := inv.api.InspectContainer(ctx, s.ID)
			if dockerapi.IsNotFound(err) {
				continue // removed meanwhile
			}
			if err != nil {
				return nil, err
			}
			st = containerStatic{imageRef: cj.Config.Image, created: cj.CreatedTime(), name: strings.TrimPrefix(cj.Name, "/")}
			inv.cache[s.ID] = st
		}
		out = append(out, compose.Container{
			ID:       s.ID,
			Name:     st.name,
			Created:  st.created,
			Running:  s.State == "running",
			State:    s.State,
			Health:   healthFromStatus(s.Status),
			ImageID:  s.ImageID,
			Content:  s.ImageContent(),
			ImageRef: st.imageRef,
			Labels:   s.Labels,
		})
	}
	for id := range inv.cache {
		if !seen[id] {
			delete(inv.cache, id)
		}
	}
	return out, nil
}

func (inv *Inventory) Projects(ctx context.Context) (map[string]*compose.Project, error) {
	cs, err := inv.Containers(ctx)
	if err != nil {
		return nil, err
	}
	return compose.GroupProjects(cs), nil
}

// healthFromStatus parses "Up 3 minutes (healthy)".
func healthFromStatus(status string) string {
	switch {
	case strings.Contains(status, "(healthy)"):
		return "healthy"
	case strings.Contains(status, "(unhealthy)"):
		return "unhealthy"
	case strings.Contains(status, "(health: starting)"):
		return "starting"
	}
	return ""
}

func (inv *Inventory) ProjectContainers(ctx context.Context, project string) ([]dockerapi.ContainerJSON, error) {
	list, err := inv.api.ListContainers(ctx, true, fmt.Sprintf("%s=%s", compose.LabelProject, project))
	if err != nil {
		return nil, err
	}
	var out []dockerapi.ContainerJSON
	for _, s := range list {
		if strings.EqualFold(s.Labels[compose.LabelOneoff], "true") {
			continue
		}
		cj, err := inv.api.InspectContainer(ctx, s.ID)
		if dockerapi.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, cj)
	}
	return out, nil
}
