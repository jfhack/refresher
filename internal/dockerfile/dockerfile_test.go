package dockerfile

import (
	"slices"
	"strings"
	"testing"
)

func TestBaseImages(t *testing.T) {
	cases := []struct {
		name string
		src  string
		b    Build
		want []string
	}{
		{"single", "FROM node:26\nRUN npm ci\n", Build{}, []string{"node:26"}},
		{"multi-stage", `# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM node:26 AS build
RUN npm ci
FROM build AS test
FROM nginx:1.31
COPY --from=build /app/dist /usr/share/nginx/html
COPY --from=ghcr.io/astral-sh/uv:0.9 /uv /bin/
COPY --from=0 /x /y
`, Build{}, []string{"node:26", "nginx:1.31", "ghcr.io/astral-sh/uv:0.9"}},
		{"args and defaults", `ARG NODE=24
ARG REGISTRY
ARG DISTRO=bookworm
FROM ${REGISTRY:-docker.io}/library/node:${NODE}-${DISTRO}
ARG NODE=99
FROM "python:3.14-$DISTRO"
`, Build{Args: map[string]string{"NODE": "26"}}, []string{"docker.io/library/node:26-bookworm", "python:3.14-bookworm"}},
		{"target stops early", "FROM golang:1.27 AS build\nFROM alpine:3.23 AS final\nFROM debian:13 AS debug\n",
			Build{Target: "final"}, []string{"golang:1.27", "alpine:3.23"}},
		{"scratch, contexts, mounts", `FROM scratch AS empty
FROM base
FROM src
RUN --mount=type=cache,target=/root/.cache \
    --mount=type=bind,from=rust:1.90,source=/usr/local/cargo,target=/cargo \
    cargo build
`, Build{Contexts: map[string]string{"base": "docker-image://alpine:3.23", "src": "/home/me/src"}}, []string{"alpine:3.23", "rust:1.90"}},
		{"continuations, comments, heredocs", `from \
  # a comment inside the instruction
  debian:13 \
  as base
RUN <<EOF
FROM not-an-image:1
EOF
COPY <<-END /etc/motd
	FROM neither:1
	END
FROM base
`, Build{}, []string{"debian:13"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := BaseImages(c.src, c.b)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, c.want) {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestBaseImagesErrors(t *testing.T) {
	cases := []struct {
		src, target, want string
	}{
		{"FROM ${BASE}\n", "", "${BASE} has no value"},
		{"ARG VER\nFROM node:$VER\n", "", "$VER has no value"},
		{"FROM node:26 AS build\n", "final", `target stage "final" not found`},
		{"FROM node:${VER#v}\n", "", "unsupported"},
		{"FROM\n", "", "FROM without an image"},
	}
	for _, c := range cases {
		_, err := BaseImages(c.src, Build{Target: c.target})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: got error %v, want %q", c.src, err, c.want)
		}
	}
}
