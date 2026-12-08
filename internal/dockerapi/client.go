package dockerapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

const DefaultHost = "unix:///var/run/docker.sock"

type Client struct {
	host    string
	baseURL string
	http    *http.Client
}

func HostFromEnv() string {
	if h := strings.TrimSpace(os.Getenv("DOCKER_HOST")); h != "" {
		return h
	}
	return DefaultHost
}

// NewClient connects to host ("unix:///path" or "tcp://host:port" without TLS).
func NewClient(host string) (*Client, error) {
	u, err := url.Parse(host)
	if err != nil {
		return nil, fmt.Errorf("docker host %q: %w", host, err)
	}
	c := &Client{host: host}
	tr := &http.Transport{MaxIdleConns: 4, IdleConnTimeout: 30 * time.Second}
	switch u.Scheme {
	case "unix":
		path := u.Path
		if path == "" {
			path = u.Opaque
		}
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		}
		c.baseURL = "http://docker"
	case "tcp":
		if os.Getenv("DOCKER_TLS_VERIFY") != "" {
			return nil, fmt.Errorf("docker host %q: TLS connections are not supported; use the unix socket", host)
		}
		c.baseURL = "http://" + u.Host
	default:
		return nil, fmt.Errorf("docker host %q: only unix:// and tcp:// are supported", host)
	}
	c.http = &http.Client{Transport: tr}
	return c, nil
}

func (c *Client) Host() string { return c.host }

type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("docker API: %d: %s", e.Status, e.Message) }

func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

func IsConflict(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusConflict
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values) (*http.Response, error) {
	u := c.baseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker API %s %s: %w", method, path, err)
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var msg struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(body, &msg) != nil || msg.Message == "" {
			msg.Message = strings.TrimSpace(string(body))
		}
		return nil, &Error{Status: resp.StatusCode, Message: msg.Message}
	}
	return resp, nil
}

func (c *Client) getJSON(ctx context.Context, path string, query url.Values, v any) error {
	resp, err := c.do(ctx, http.MethodGet, path, query)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		return fmt.Errorf("docker API GET %s: decoding answer: %w", path, err)
	}
	return nil
}

func (c *Client) Ping(ctx context.Context) error {
	resp, err := c.do(ctx, http.MethodGet, "/_ping", nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

type Version struct {
	Version    string `json:"Version"`
	APIVersion string `json:"ApiVersion"`
	OS         string `json:"Os"`
	Arch       string `json:"Arch"`
}

func (c *Client) Version(ctx context.Context) (Version, error) {
	var v Version
	err := c.getJSON(ctx, "/version", nil, &v)
	return v, err
}

type Info struct {
	Name           string `json:"Name"`
	RegistryConfig struct {
		InsecureRegistryCIDRs []string `json:"InsecureRegistryCIDRs"`
		IndexConfigs          map[string]struct {
			Name   string `json:"Name"`
			Secure bool   `json:"Secure"`
		} `json:"IndexConfigs"`
	} `json:"RegistryConfig"`
}

func (c *Client) Info(ctx context.Context) (Info, error) {
	var v Info
	err := c.getJSON(ctx, "/info", nil, &v)
	return v, err
}

type ContainerSummary struct {
	ID      string            `json:"Id"`
	Names   []string          `json:"Names"`
	Image   string            `json:"Image"` // may be an image ID; use ContainerJSON.Config.Image
	ImageID string            `json:"ImageID"`
	Created int64             `json:"Created"`
	Labels  map[string]string `json:"Labels"`
	State   string            `json:"State"`
	Status  string            `json:"Status"`

	ImageManifestDescriptor *Descriptor `json:"ImageManifestDescriptor"`
}

// Descriptor: an OCI content descriptor.
type Descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
}

// ImageContent: the platform image manifest the container was created from,
// under the containerd image store (see ImageInspect.ContentID), or else
// its image ID.
func (c ContainerSummary) ImageContent() string {
	if d := c.ImageManifestDescriptor; d != nil && d.Digest != "" {
		return d.Digest
	}
	return c.ImageID
}

func (c *Client) ListContainers(ctx context.Context, all bool, labels ...string) ([]ContainerSummary, error) {
	q := url.Values{}
	if all {
		q.Set("all", "1")
	}
	if len(labels) > 0 {
		f, _ := json.Marshal(map[string][]string{"label": labels})
		q.Set("filters", string(f))
	}
	var out []ContainerSummary
	err := c.getJSON(ctx, "/containers/json", q, &out)
	return out, err
}

type ContainerJSON struct {
	ID      string `json:"Id"`
	Created string `json:"Created"`
	Name    string `json:"Name"`
	Image   string `json:"Image"` // image ID
	State   struct {
		Status  string `json:"Status"`
		Running bool   `json:"Running"`
		Health  *struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"State"`
	Config struct {
		Image  string            `json:"Image"` // reference it was created from
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	ImageManifestDescriptor *Descriptor `json:"ImageManifestDescriptor"`
}

func (c ContainerJSON) ImageContent() string {
	if d := c.ImageManifestDescriptor; d != nil && d.Digest != "" {
		return d.Digest
	}
	return c.Image
}

func (c ContainerJSON) CreatedTime() time.Time {
	t, _ := time.Parse(time.RFC3339Nano, c.Created)
	return t
}

func (c ContainerJSON) HealthStatus() string {
	if c.State.Health == nil {
		return ""
	}
	return c.State.Health.Status
}

func (c *Client) InspectContainer(ctx context.Context, id string) (ContainerJSON, error) {
	var v ContainerJSON
	err := c.getJSON(ctx, "/containers/"+url.PathEscape(id)+"/json", nil, &v)
	return v, err
}

type ImageInspect struct {
	ID          string          `json:"Id"`
	RepoTags    []string        `json:"RepoTags"`
	RepoDigests []string        `json:"RepoDigests"`
	Manifests   []ImageManifest `json:"Manifests"` // containerd image store only
}

type ImageManifest struct {
	ID        string `json:"ID"`
	Kind      string `json:"Kind"`
	Available bool   `json:"Available"`
}

// ContentID tells whether two images run the same. With the containerd image
// store, ID is the index, which every build changes (attestations), while
// Compose and containers go by the platform image manifest: ContentID is that
// manifest when the image has one platform, and ID otherwise.
func (i ImageInspect) ContentID() string {
	if ms := i.PlatformManifests(); len(ms) == 1 {
		return ms[0]
	}
	return i.ID
}

// PlatformManifests: the available platform image manifests (containerd image store only).
func (i ImageInspect) PlatformManifests() []string {
	var out []string
	for _, m := range i.Manifests {
		if m.Kind == "image" && m.Available {
			out = append(out, m.ID)
		}
	}
	return out
}

// Contains: whether a container whose ImageContent is content runs this image.
func (i ImageInspect) Contains(content string) bool {
	return content != "" && (content == i.ID || slices.Contains(i.PlatformManifests(), content))
}

func (c *Client) InspectImage(ctx context.Context, nameOrID string) (ImageInspect, error) {
	var v ImageInspect
	// The daemon's router accepts '/' and ':' inside the name.
	err := c.getJSON(ctx, "/images/"+nameOrID+"/json", url.Values{"manifests": {"1"}}, &v)
	return v, err
}

func (c *Client) RemoveImage(ctx context.Context, id string) error {
	resp, err := c.do(ctx, http.MethodDelete, "/images/"+id, nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}
