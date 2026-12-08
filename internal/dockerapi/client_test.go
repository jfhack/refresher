package dockerapi

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"testing"
)

func fakeDaemon(t *testing.T, h http.Handler) *Client {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	c, err := NewClient("unix://" + sock)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestClientUnversionedPathsAndErrors(t *testing.T) {
	var seen []string
	mux := http.NewServeMux()
	mux.HandleFunc("/containers/json", func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.String())
		json.NewEncoder(w).Encode([]map[string]any{{"Id": "abc", "Labels": map[string]string{"com.docker.compose.project": "web"}, "State": "running"}})
	})
	mux.HandleFunc("/images/", func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusConflict)
			w.Write([]byte(`{"message":"image is being used by running container"}`))
		case r.URL.Path == "/images/localhost:5000/test:1.31/json":
			json.NewEncoder(w).Encode(map[string]any{"Id": "sha256:1", "RepoDigests": []string{"localhost:5000/test@sha256:aa"}})
		default:
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"message":"No such image"}`))
		}
	})
	c := fakeDaemon(t, mux)
	ctx := context.Background()

	cs, err := c.ListContainers(ctx, true, "com.docker.compose.project")
	if err != nil || len(cs) != 1 || cs[0].ID != "abc" {
		t.Fatalf("ListContainers = %+v, %v", cs, err)
	}
	if seen[0] != `/containers/json?all=1&filters=%7B%22label%22%3A%5B%22com.docker.compose.project%22%5D%7D` {
		t.Errorf("list URL = %s (must be unversioned, with label filter)", seen[0])
	}
	img, err := c.InspectImage(ctx, "localhost:5000/test:1.31")
	if err != nil || img.ID != "sha256:1" {
		t.Fatalf("InspectImage = %+v, %v", img, err)
	}
	if _, err := c.InspectImage(ctx, "nope:1"); !IsNotFound(err) {
		t.Errorf("want not-found, got %v", err)
	}
	if err := c.RemoveImage(ctx, "sha256:1"); !IsConflict(err) || err.Error() != "docker API: 409: image is being used by running container" {
		t.Errorf("want conflict with daemon message, got %v", err)
	}
}

func TestNewClientRejectsUnsupportedHosts(t *testing.T) {
	for _, h := range []string{"ssh://host", "npipe:////./pipe/docker_engine", "://bad"} {
		if _, err := NewClient(h); err == nil {
			t.Errorf("NewClient(%q) succeeded", h)
		}
	}
	if _, err := NewClient("tcp://127.0.0.1:2375"); err != nil {
		t.Errorf("tcp host: %v", err)
	}
}

func TestImageContentID(t *testing.T) {
	// As the containerd image store answers /images/<name>/json?manifests=1.
	var img ImageInspect
	if err := json.Unmarshal([]byte(`{"Id":"sha256:index","Manifests":[
		{"ID":"sha256:amd64","Kind":"image","Available":true},
		{"ID":"sha256:att","Kind":"attestation","Available":true},
		{"ID":"sha256:arm64","Kind":"image","Available":false}]}`), &img); err != nil {
		t.Fatal(err)
	}
	if got := img.ContentID(); got != "sha256:amd64" {
		t.Errorf("containerd store: ContentID = %s, want the one available platform image", got)
	}
	img.Manifests[2].Available = true
	if got := img.ContentID(); got != "sha256:index" {
		t.Errorf("two platforms available: ContentID = %s, want the ID", got)
	}
	if !img.Contains("sha256:arm64") || !img.Contains("sha256:index") || img.Contains("sha256:att") || img.Contains("") {
		t.Error("Contains: the ID and the available platform images, nothing else")
	}
	if got := (ImageInspect{ID: "sha256:config"}).ContentID(); got != "sha256:config" {
		t.Errorf("classic store: ContentID = %s, want the ID", got)
	}
}

func TestContainerImageContent(t *testing.T) {
	// As the containerd image store answers /containers/json and /containers/<id>/json.
	var s []ContainerSummary
	if err := json.Unmarshal([]byte(`[{"Id":"a","ImageID":"sha256:index","ImageManifestDescriptor":{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:amd64"}},
		{"Id":"b","ImageID":"sha256:config"}]`), &s); err != nil {
		t.Fatal(err)
	}
	if s[0].ImageContent() != "sha256:amd64" || s[1].ImageContent() != "sha256:config" {
		t.Errorf("summaries: %s, %s", s[0].ImageContent(), s[1].ImageContent())
	}
	var c ContainerJSON
	if err := json.Unmarshal([]byte(`{"Id":"a","Image":"sha256:index","ImageManifestDescriptor":{"digest":"sha256:amd64"}}`), &c); err != nil {
		t.Fatal(err)
	}
	if c.ImageContent() != "sha256:amd64" || (ContainerJSON{Image: "sha256:config"}).ImageContent() != "sha256:config" {
		t.Errorf("inspect: %s", c.ImageContent())
	}
}
