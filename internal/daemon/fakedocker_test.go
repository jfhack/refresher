package daemon

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jfhack/refresher/internal/compose"
	"github.com/jfhack/refresher/internal/dockerapi"
	"github.com/jfhack/refresher/internal/registry"
)

type fakeDocker struct {
	mu         sync.Mutex
	containers map[string]*fakeContainer
	images     map[string]*fakeImage
	tags       map[string]string
	removed    []string
	inspects   int
	templates  map[string]map[string]*fakeContainer
	seq        int
	containerd bool // the containerd image store: a build deletes the image the tag pointed to
	sameBuilds bool // with containerd: a build gives a new index around the same platform image
}

func normRef(s string) string {
	if r, err := registry.ParseReference(s); err == nil {
		return r.String()
	}
	return s
}

type fakeContainer struct {
	id, name, imageRef, imageID string
	content                     string // its ImageManifestDescriptor, under the containerd image store
	created                     time.Time
	running                     bool
	health                      string
	labels                      map[string]string
}

type fakeImage struct {
	id          string
	content     string // the platform manifest, under the containerd image store; "" means the ID
	repoDigests []string
}

func (i *fakeImage) contentID() string {
	if i.content != "" {
		return i.content
	}
	return i.id
}

// runs: what compose compares to decide whether to recreate the container.
func (c *fakeContainer) descriptor() *dockerapi.Descriptor {
	if c.content == "" {
		return nil
	}
	return &dockerapi.Descriptor{MediaType: "application/vnd.oci.image.manifest.v1+json", Digest: c.content}
}

func (c *fakeContainer) runs() string {
	if c.content != "" {
		return c.content
	}
	return c.imageID
}

// contentLocked: what a container created from the image runs.
func (f *fakeDocker) contentLocked(id string) string {
	if img, ok := f.images[id]; ok {
		return img.contentID()
	}
	return id
}

func newFakeDocker() *fakeDocker {
	return &fakeDocker{containers: map[string]*fakeContainer{}, images: map[string]*fakeImage{}, tags: map[string]string{}, templates: map[string]map[string]*fakeContainer{}}
}

func (f *fakeDocker) addImage(id string, tag string, repoDigests ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.images[id] = &fakeImage{id: id, repoDigests: repoDigests}
	if tag != "" {
		f.tags[normRef(tag)] = id
	}
}

func (f *fakeDocker) addService(project, service, imageRef, imageID string, running bool, extra map[string]string) *fakeContainer {
	f.mu.Lock()
	defer f.mu.Unlock()
	labels := map[string]string{
		compose.LabelProject:     project,
		compose.LabelService:     service,
		compose.LabelWorkingDir:  "/srv/" + project,
		compose.LabelConfigFiles: "/srv/" + project + "/compose.yml",
		compose.LabelOneoff:      "False",
	}
	for k, v := range extra {
		labels[k] = v
	}
	if f.templates[project] == nil {
		f.templates[project] = map[string]*fakeContainer{}
	}
	f.templates[project][service] = &fakeContainer{imageRef: imageRef, labels: labels}
	return f.createLocked(project, service, imageID, running)
}

func (f *fakeDocker) createLocked(project, service, imageID string, running bool) *fakeContainer {
	tpl := f.templates[project][service]
	f.seq++
	labels := map[string]string{}
	for k, v := range tpl.labels {
		labels[k] = v
	}
	c := &fakeContainer{id: fmt.Sprintf("c%03d-%s-%s", f.seq, project, service), name: project + "-" + service + "-1",
		imageRef: tpl.imageRef, imageID: imageID, created: time.Date(2026, 1, 1, 0, 0, f.seq, 0, time.UTC), running: running, labels: labels}
	if img := f.images[imageID]; img != nil {
		c.content = img.content
	}
	f.containers[c.id] = c
	return c
}

func (f *fakeDocker) serviceContainersLocked(project, service string) []*fakeContainer {
	var out []*fakeContainer
	for _, c := range f.containers {
		if c.labels[compose.LabelProject] == project && c.labels[compose.LabelService] == service {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeDocker) composeUp(project string, services []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, svc := range services {
		tpl := f.templates[project][svc]
		if tpl == nil {
			return fmt.Errorf("no such service: %s", svc)
		}
		want := f.tags[normRef(tpl.imageRef)]
		if want == "" {
			return fmt.Errorf("image %s not found locally", tpl.imageRef)
		}
		cs := f.serviceContainersLocked(project, svc)
		if len(cs) == 0 {
			f.createLocked(project, svc, want, true)
			continue
		}
		for _, c := range cs {
			if c.runs() != f.contentLocked(want) {
				delete(f.containers, c.id)
				f.createLocked(project, svc, want, true)
			} else {
				c.running = true
			}
		}
	}
	return nil
}

func (f *fakeDocker) composeDown(project string, services []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, svc := range services {
		for _, c := range f.serviceContainersLocked(project, svc) {
			delete(f.containers, c.id)
		}
	}
}

func (f *fakeDocker) runningImages(project, service string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.serviceContainersLocked(project, service) {
		if c.running {
			out = append(out, c.imageID)
		}
	}
	sort.Strings(out)
	return out
}

func (f *fakeDocker) containerCount(project, service string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.serviceContainersLocked(project, service))
}

func (f *fakeDocker) Ping(context.Context) error { return nil }

func (f *fakeDocker) Info(context.Context) (dockerapi.Info, error) { return dockerapi.Info{}, nil }

func (f *fakeDocker) ListContainers(_ context.Context, all bool, labels ...string) ([]dockerapi.ContainerSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []dockerapi.ContainerSummary
	ids := make([]string, 0, len(f.containers))
	for id := range f.containers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
next:
	for _, id := range ids {
		c := f.containers[id]
		if !all && !c.running {
			continue
		}
		for _, l := range labels {
			k, v, hasV := strings.Cut(l, "=")
			got, ok := c.labels[k]
			if !ok || (hasV && got != v) {
				continue next
			}
		}
		state, status := "exited", "Exited (0)"
		if c.running {
			state, status = "running", "Up 1 minute"
			if c.health != "" {
				status += " (" + c.health + ")"
			}
		}
		out = append(out, dockerapi.ContainerSummary{ID: c.id, Names: []string{"/" + c.name}, Image: c.imageRef, ImageID: c.imageID,
			Created: c.created.Unix(), Labels: c.labels, State: state, Status: status, ImageManifestDescriptor: c.descriptor()})
	}
	return out, nil
}

func (f *fakeDocker) InspectContainer(_ context.Context, id string) (dockerapi.ContainerJSON, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inspects++
	c, ok := f.containers[id]
	if !ok {
		return dockerapi.ContainerJSON{}, &dockerapi.Error{Status: 404, Message: "no such container"}
	}
	var j dockerapi.ContainerJSON
	j.ID, j.Name, j.Image, j.Created = c.id, "/"+c.name, c.imageID, c.created.Format(time.RFC3339Nano)
	j.State.Running = c.running
	j.State.Status = map[bool]string{true: "running", false: "exited"}[c.running]
	if c.health != "" {
		j.State.Health = &struct {
			Status string `json:"Status"`
		}{Status: c.health}
	}
	j.Config.Image, j.Config.Labels = c.imageRef, c.labels
	j.ImageManifestDescriptor = c.descriptor()
	return j, nil
}

func (f *fakeDocker) InspectImage(_ context.Context, nameOrID string) (dockerapi.ImageInspect, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := nameOrID
	if tid, ok := f.tags[normRef(nameOrID)]; ok {
		id = tid
	}
	img, ok := f.images[id]
	if !ok {
		return dockerapi.ImageInspect{}, &dockerapi.Error{Status: 404, Message: "No such image: " + nameOrID}
	}
	var tags []string
	for t, tid := range f.tags {
		if tid == id {
			tags = append(tags, t)
		}
	}
	out := dockerapi.ImageInspect{ID: img.id, RepoTags: tags, RepoDigests: img.repoDigests}
	if img.content != "" {
		out.Manifests = []dockerapi.ImageManifest{
			{ID: img.content, Kind: "image", Available: true},
			{ID: "sha256:attestation-" + strings.TrimPrefix(img.id, "sha256:"), Kind: "attestation", Available: true},
		}
	}
	return out, nil
}

func (f *fakeDocker) RemoveImage(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.containers {
		if c.imageID == id {
			return &dockerapi.Error{Status: 409, Message: "image is being used by container " + c.id}
		}
	}
	if _, ok := f.images[id]; !ok {
		return &dockerapi.Error{Status: 404, Message: "no such image"}
	}
	delete(f.images, id)
	f.removed = append(f.removed, id)
	return nil
}

// build tags a new image for the service, like docker compose build.
func (f *fakeDocker) build(project, service string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	id := fmt.Sprintf("sha256:build-%d", f.seq)
	ref := normRef(f.templates[project][service].imageRef)
	img := &fakeImage{id: id}
	if old := f.tags[ref]; f.containerd {
		img.content = fmt.Sprintf("sha256:manifest-%d", f.seq)
		if f.sameBuilds {
			img.content = f.contentLocked(old)
		}
		delete(f.images, old)
	}
	f.images[id] = img
	f.tags[ref] = id
	return id
}
