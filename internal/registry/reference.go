package registry

import (
	"fmt"
	"regexp"
	"strings"
)

const (
	dockerHubDomain   = "docker.io"
	dockerHubRegistry = "registry-1.docker.io"
	DockerHubAuthKey  = "https://index.docker.io/v1/"
)

var (
	pathComponentRE = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*$`)
	domainRE        = regexp.MustCompile(`^(?:[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?(?:\.[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?)*|\[[0-9a-fA-F:]+\])(?::[0-9]+)?$`)
	tagRE           = regexp.MustCompile(`^[\w][\w.-]{0,127}$`)
	digestRE        = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*(?:[-_+.][A-Za-z][A-Za-z0-9]*)*:[0-9a-fA-F]{32,}$`)
	hexIDRE         = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type Reference struct {
	domain string
	path   string
	tag    string
	digest string
}

func ParseReference(s string) (Reference, error) {
	orig := s
	if s == "" {
		return Reference{}, fmt.Errorf("empty image reference")
	}
	if strings.HasPrefix(s, "sha256:") || hexIDRE.MatchString(s) {
		return Reference{}, fmt.Errorf("%q is an image ID, not a reference", orig)
	}
	var r Reference
	if i := strings.IndexByte(s, '@'); i >= 0 {
		r.digest, s = s[i+1:], s[:i]
		if !digestRE.MatchString(r.digest) {
			return Reference{}, fmt.Errorf("image reference %q: invalid digest", orig)
		}
	}
	if i := strings.LastIndexByte(s, ':'); i >= 0 && !strings.Contains(s[i+1:], "/") {
		r.tag, s = s[i+1:], s[:i]
		if !tagRE.MatchString(r.tag) {
			return Reference{}, fmt.Errorf("image reference %q: invalid tag", orig)
		}
	}
	if i := strings.IndexByte(s, '/'); i == -1 ||
		(!strings.ContainsAny(s[:i], ".:") && s[:i] != "localhost" && strings.ToLower(s[:i]) == s[:i]) {
		r.domain, r.path = dockerHubDomain, s
	} else {
		r.domain, r.path = s[:i], s[i+1:]
	}
	if r.domain == "index.docker.io" {
		r.domain = dockerHubDomain
	}
	if !domainRE.MatchString(r.domain) {
		return Reference{}, fmt.Errorf("image reference %q: invalid registry host %q", orig, r.domain)
	}
	if r.domain == dockerHubDomain && !strings.Contains(r.path, "/") {
		r.path = "library/" + r.path
	}
	for _, c := range strings.Split(r.path, "/") {
		if !pathComponentRE.MatchString(c) {
			return Reference{}, fmt.Errorf("image reference %q: invalid repository name (must be lowercase)", orig)
		}
	}
	if r.tag == "" && r.digest == "" {
		r.tag = "latest"
	}
	return r, nil
}

func MustParseReference(s string) Reference {
	r, err := ParseReference(s)
	if err != nil {
		panic(err)
	}
	return r
}

func (r Reference) Domain() string { return r.domain }

func (r Reference) Path() string { return r.path }

func (r Reference) Tag() string { return r.tag }

func (r Reference) Digest() string { return r.digest }

func (r Reference) IsPinned() bool { return r.digest != "" }

func (r Reference) IsZero() bool { return r.domain == "" }

func (r Reference) Name() string { return r.domain + "/" + r.path }

func (r Reference) String() string {
	s := r.Name()
	if r.tag != "" {
		s += ":" + r.tag
	}
	if r.digest != "" {
		s += "@" + r.digest
	}
	return s
}

func (r Reference) Familiar() string {
	name := r.Name()
	if r.domain == dockerHubDomain {
		name = strings.TrimPrefix(r.path, "library/")
	}
	if r.tag != "" {
		name += ":" + r.tag
	}
	if r.digest != "" {
		name += "@" + r.digest
	}
	return name
}

func (r Reference) RegistryHost() string {
	if r.domain == dockerHubDomain {
		return dockerHubRegistry
	}
	return r.domain
}

func (r Reference) AuthKeys() []string {
	if r.domain == dockerHubDomain {
		return []string{DockerHubAuthKey, "index.docker.io", "docker.io", "registry-1.docker.io", "https://index.docker.io", "https://registry-1.docker.io"}
	}
	return []string{r.domain, "https://" + r.domain, "http://" + r.domain, "https://" + r.domain + "/v2/", "https://" + r.domain + "/v1/"}
}

func (r Reference) helperKeys() []string {
	if r.domain == dockerHubDomain {
		return []string{"index.docker.io", "docker.io", "registry-1.docker.io", DockerHubAuthKey}
	}
	return []string{r.domain}
}

func (r Reference) HelperServerURL() string {
	if r.domain == dockerHubDomain {
		return DockerHubAuthKey
	}
	return r.domain
}

func (r Reference) DigestsFor(repoDigests []string) []string {
	var out []string
	for _, rd := range repoDigests {
		name, dg, ok := strings.Cut(rd, "@")
		if !ok {
			continue
		}
		other, err := ParseReference(name)
		if err != nil || other.Name() != r.Name() {
			continue
		}
		out = append(out, dg)
	}
	return out
}
