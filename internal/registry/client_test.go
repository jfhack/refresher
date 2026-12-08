package registry

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestParseChallenges(t *testing.T) {
	got := ParseChallenges([]string{
		`Bearer realm="https://auth.docker.io/token",service="registry.docker.io",scope="repository:library/nginx:pull"`,
		`Basic realm="needs, \"comma\""`,
		`Bearer realm=https://x/t, service=svc Basic realm="b"`,
	})
	if len(got) != 4 {
		t.Fatalf("got %d challenges: %+v", len(got), got)
	}
	if got[0].Scheme != "bearer" || got[0].Params["realm"] != "https://auth.docker.io/token" ||
		got[0].Params["service"] != "registry.docker.io" || got[0].Params["scope"] != "repository:library/nginx:pull" {
		t.Errorf("challenge 0 = %+v", got[0])
	}
	if got[1].Scheme != "basic" || got[1].Params["realm"] != `needs, "comma"` {
		t.Errorf("challenge 1 = %+v", got[1])
	}
	if got[2].Params["realm"] != "https://x/t" || got[2].Params["service"] != "svc" || got[3].Scheme != "basic" {
		t.Errorf("challenges 2/3 = %+v %+v", got[2], got[3])
	}
}

type staticCreds struct {
	c   Credentials
	err error
}

func (s staticCreds) Credentials(context.Context, Reference) (Credentials, error) { return s.c, s.err }

type fakeRegistry struct {
	srv          *httptest.Server
	digest       string
	sendDigest   bool
	manifest     string
	tokenHits    atomic.Int32
	manifestHits atomic.Int32
	wantUser     string
	status       int
	basicOnly    bool
}

func newFakeRegistry(t *testing.T) *fakeRegistry {
	r := &fakeRegistry{digest: "sha256:" + strings.Repeat("ab", 32), sendDigest: true, manifest: `{"schemaVersion":2}`}
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, req *http.Request) {
		r.tokenHits.Add(1)
		if req.URL.Query().Get("scope") != "repository:team/app:pull" || req.URL.Query().Get("service") != "fake" {
			http.Error(w, "bad scope/service "+req.URL.RawQuery, http.StatusBadRequest)
			return
		}
		if r.wantUser != "" {
			u, p, ok := req.BasicAuth()
			if !ok || u+":"+p != r.wantUser {
				http.Error(w, "bad credentials", http.StatusUnauthorized)
				return
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"token": "tok-123", "expires_in": 300})
	})
	mux.HandleFunc("/v2/team/app/manifests/1.31", func(w http.ResponseWriter, req *http.Request) {
		r.manifestHits.Add(1)
		if r.status != 0 {
			w.WriteHeader(r.status)
			return
		}
		if r.basicOnly {
			if u, p, ok := req.BasicAuth(); !ok || u != "bob" || p != "pw" {
				w.Header().Set("WWW-Authenticate", `Basic realm="fake"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		} else if req.Header.Get("Authorization") != "Bearer tok-123" {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="fake",scope="repository:team/app:pull"`, r.srv.URL))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if accept := strings.Join(req.Header.Values("Accept"), ","); !strings.Contains(accept, "application/vnd.oci.image.index.v1+json") ||
			!strings.Contains(accept, "application/vnd.docker.distribution.manifest.list.v2+json") {
			http.Error(w, "missing Accept", http.StatusBadRequest)
			return
		}
		if r.sendDigest {
			w.Header().Set("Docker-Content-Digest", r.digest)
		}
		if req.Method == http.MethodGet {
			w.Write([]byte(r.manifest))
		}
	})
	r.srv = httptest.NewTLSServer(mux)
	t.Cleanup(r.srv.Close)
	return r
}

func (r *fakeRegistry) ref() Reference {
	u, _ := url.Parse(r.srv.URL)
	return MustParseReference(u.Host + "/team/app:1.31")
}

func (r *fakeRegistry) client(creds Credentials) *Client {
	return NewClient(staticCreds{c: creds}, WithHTTPClient(r.srv.Client()))
}

func TestDigestBearerFlowAndCaching(t *testing.T) {
	reg := newFakeRegistry(t)
	reg.wantUser = "alice:secret"
	c := reg.client(Credentials{Username: "alice", Password: "secret"})
	for i := 0; i < 3; i++ {
		dg, err := c.Digest(context.Background(), reg.ref())
		if err != nil {
			t.Fatal(err)
		}
		if dg != reg.digest {
			t.Errorf("digest = %s", dg)
		}
	}
	if n := reg.tokenHits.Load(); n != 1 {
		t.Errorf("token fetched %d times, want 1 (cached)", n)
	}
	if n := reg.manifestHits.Load(); n != 4 {
		t.Errorf("manifest requests = %d, want 4 (401 + 3 HEADs)", n)
	}
}

func TestDigestBadCredentials(t *testing.T) {
	reg := newFakeRegistry(t)
	reg.wantUser = "alice:secret"
	_, err := reg.client(Credentials{Username: "alice", Password: "wrong"}).Digest(context.Background(), reg.ref())
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusUnauthorized {
		t.Fatalf("want 401 StatusError, got %v", err)
	}
}

func TestDigestFallsBackToGet(t *testing.T) {
	reg := newFakeRegistry(t)
	reg.sendDigest = false
	dg, err := reg.client(Credentials{}).Digest(context.Background(), reg.ref())
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(reg.manifest))
	if want := "sha256:" + hex.EncodeToString(sum[:]); dg != want {
		t.Errorf("digest = %s, want sha256 of body %s", dg, want)
	}
}

func TestDigestBasicAuth(t *testing.T) {
	reg := newFakeRegistry(t)
	reg.basicOnly = true
	if _, err := reg.client(Credentials{}).Digest(context.Background(), reg.ref()); err == nil || !strings.Contains(err.Error(), "docker login") {
		t.Errorf("anonymous against basic auth: want a docker login hint, got %v", err)
	}
	dg, err := reg.client(Credentials{Username: "bob", Password: "pw"}).Digest(context.Background(), reg.ref())
	if err != nil || dg != reg.digest {
		t.Errorf("basic auth: %s, %v", dg, err)
	}
}

func TestDigestErrorStatuses(t *testing.T) {
	for _, code := range []int{http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests, http.StatusBadGateway} {
		reg := newFakeRegistry(t)
		reg.status = code
		_, err := reg.client(Credentials{}).Digest(context.Background(), reg.ref())
		var se *StatusError
		if !errors.As(err, &se) || se.Code != code {
			t.Errorf("status %d: got %v", code, err)
		}
	}
}

func TestInsecureRegistryFallsBackToHTTP(t *testing.T) {
	digest := "sha256:" + strings.Repeat("cd", 32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Docker-Content-Digest", digest)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	ref := MustParseReference(u.Host + "/test:1")

	secure := NewClient(staticCreds{})
	if _, err := secure.Digest(context.Background(), ref); err == nil {
		t.Fatal("plain HTTP must not be used for a registry Docker considers secure")
	}
	policy := NewInsecurePolicy(nil, nil)
	if !policy.Insecure(u.Host) || !policy.Insecure("localhost:5000") || policy.Insecure("ghcr.io") {
		t.Fatal("insecure policy defaults are wrong")
	}
	c := NewClient(staticCreds{}, WithInsecure(policy.Insecure))
	dg, err := c.Digest(context.Background(), ref)
	if err != nil || dg != digest {
		t.Fatalf("insecure fallback: %s, %v", dg, err)
	}
	if !NewInsecurePolicy([]string{"myreg.lan:5000"}, []string{"10.0.0.0/8"}).Insecure("myreg.lan:5000") {
		t.Error("named insecure registry not recognized")
	}
}

func writeDockerConfig(t *testing.T, v any) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.json")
	raw, _ := json.Marshal(v)
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDockerConfigCredentials(t *testing.T) {
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	path := writeDockerConfig(t, map[string]any{
		"auths": map[string]any{
			"https://index.docker.io/v1/": map[string]string{"auth": b64("hubuser:hubpass")},
			"ghcr.io":                     map[string]string{"auth": b64("gh:token:with:colons")},
			"registry.example.com":        map[string]string{"identitytoken": "refresh-me"},
			"empty.example.com":           map[string]string{},
		},
		"credHelpers": map[string]string{"helped.example.com": "fake", "missing.example.com": "notinstalled"},
	})
	s := NewDockerConfigStore(path)
	s.lookPath = func(name string) (string, error) {
		if name == "docker-credential-fake" {
			return "/bin/docker-credential-fake", nil
		}
		return "", errors.New("not found")
	}
	s.runHelper = func(_ context.Context, bin, server string) ([]byte, error) {
		if server == "helped.example.com" {
			return []byte(`{"ServerURL":"helped.example.com","Username":"<token>","Secret":"idtok"}`), nil
		}
		return []byte("credentials not found in native keychain"), errors.New("exit status 1")
	}
	ctx := context.Background()
	cases := map[string]Credentials{
		"nginx:1":                       {Username: "hubuser", Password: "hubpass"},
		"docker.io/library/nginx:1":     {Username: "hubuser", Password: "hubpass"},
		"ghcr.io/x/y:1":                 {Username: "gh", Password: "token:with:colons"},
		"registry.example.com/a:1":      {IdentityToken: "refresh-me"},
		"helped.example.com/a:1":        {IdentityToken: "idtok"},
		"missing.example.com/a:1":       {},
		"empty.example.com/a:1":         {},
		"unknown.example.com/a:1":       {},
		"localhost:5000/test:1.31":      {},
		"index.docker.io/library/x:1.0": {Username: "hubuser", Password: "hubpass"},
	}
	for ref, want := range cases {
		got, err := s.Credentials(ctx, MustParseReference(ref))
		if err != nil {
			t.Errorf("%s: %v", ref, err)
			continue
		}
		if got != want {
			t.Errorf("%s: got %+v, want %+v", ref, got, want)
		}
	}

	path2 := writeDockerConfig(t, map[string]any{"credsStore": "fake", "auths": map[string]any{"ghcr.io": map[string]string{"auth": b64("a:b")}}})
	s2 := NewDockerConfigStore(path2)
	s2.lookPath, s2.runHelper = s.lookPath, s.runHelper
	if got, _ := s2.Credentials(ctx, MustParseReference("ghcr.io/x:1")); got.Username != "a" {
		t.Errorf("credsStore fallback = %+v", got)
	}
	if got, err := NewDockerConfigStore(filepath.Join(t.TempDir(), "nope.json")).Credentials(ctx, MustParseReference("nginx:1")); err != nil || !got.IsZero() {
		t.Errorf("missing config: %+v %v", got, err)
	}
}

func TestDockerConfigPath(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", "/root/.docker")
	if got := DockerConfigPath(); got != "/root/.docker/config.json" {
		t.Errorf("DockerConfigPath = %s", got)
	}
}
