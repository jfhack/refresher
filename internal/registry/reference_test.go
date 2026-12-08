package registry

import (
	"slices"
	"testing"
)

func TestParseReferenceNormalization(t *testing.T) {
	cases := []struct{ in, norm, familiar, host string }{
		{"nginx", "docker.io/library/nginx:latest", "nginx:latest", "registry-1.docker.io"},
		{"nginx:1.31", "docker.io/library/nginx:1.31", "nginx:1.31", "registry-1.docker.io"},
		{"docker.io/library/nginx:1.31", "docker.io/library/nginx:1.31", "nginx:1.31", "registry-1.docker.io"},
		{"index.docker.io/library/nginx:1.31", "docker.io/library/nginx:1.31", "nginx:1.31", "registry-1.docker.io"},
		{"library/nginx:1.31", "docker.io/library/nginx:1.31", "nginx:1.31", "registry-1.docker.io"},
		{"grafana/grafana:11.0.0", "docker.io/grafana/grafana:11.0.0", "grafana/grafana:11.0.0", "registry-1.docker.io"},
		{"ghcr.io/acme/app:v1", "ghcr.io/acme/app:v1", "ghcr.io/acme/app:v1", "ghcr.io"},
		{"localhost:5000/test:1.31", "localhost:5000/test:1.31", "localhost:5000/test:1.31", "localhost:5000"},
		{"localhost:5000/test", "localhost:5000/test:latest", "localhost:5000/test:latest", "localhost:5000"},
		{"localhost/test:1", "localhost/test:1", "localhost/test:1", "localhost"},
		{"registry.example.com:8443/a/b/c:1.0-rc_1", "registry.example.com:8443/a/b/c:1.0-rc_1", "registry.example.com:8443/a/b/c:1.0-rc_1", "registry.example.com:8443"},
		{"quay.io/prometheus/node-exporter", "quay.io/prometheus/node-exporter:latest", "quay.io/prometheus/node-exporter:latest", "quay.io"},
	}
	for _, c := range cases {
		r, err := ParseReference(c.in)
		if err != nil {
			t.Errorf("ParseReference(%q): %v", c.in, err)
			continue
		}
		if r.String() != c.norm || r.Familiar() != c.familiar || r.RegistryHost() != c.host {
			t.Errorf("ParseReference(%q) = %s / %s / %s, want %s / %s / %s", c.in, r, r.Familiar(), r.RegistryHost(), c.norm, c.familiar, c.host)
		}
	}
	if MustParseReference("nginx:1.31") != MustParseReference("docker.io/library/nginx:1.31") {
		t.Error("nginx:1.31 and docker.io/library/nginx:1.31 must be equal")
	}
}

func TestParseReferencePinnedAndInvalid(t *testing.T) {
	const dg = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	r := MustParseReference("nginx:1.31@" + dg)
	if !r.IsPinned() || r.Digest() != dg || r.Tag() != "1.31" {
		t.Errorf("pinned: %+v", r)
	}
	r = MustParseReference("nginx@" + dg)
	if !r.IsPinned() || r.Tag() != "" || r.String() != "docker.io/library/nginx@"+dg {
		t.Errorf("digest only: %s", r)
	}
	for _, bad := range []string{"", "NGINX:1", "nginx:", "nginx:bad tag", "nginx@sha256:xyz", dg, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", "a//b", "-x/y"} {
		if _, err := ParseReference(bad); err == nil {
			t.Errorf("ParseReference(%q) succeeded, want error", bad)
		}
	}
}

func TestDigestsFor(t *testing.T) {
	r := MustParseReference("nginx:1.31")
	got := r.DigestsFor([]string{
		"nginx@sha256:aaaa",
		"docker.io/library/nginx@sha256:bbbb",
		"myreg.example/nginx@sha256:cccc",
		"broken",
	})
	if !slices.Equal(got, []string{"sha256:aaaa", "sha256:bbbb"}) {
		t.Errorf("DigestsFor = %v", got)
	}
}
