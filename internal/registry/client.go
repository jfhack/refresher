package registry

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Accepting index types yields the multi-platform digest, which docker pull records.
var manifestMediaTypes = []string{
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
	"application/vnd.docker.distribution.manifest.v2+json",
}

type StatusError struct {
	Code int
	URL  string
	Body string
}

func (e *StatusError) Error() string {
	msg := fmt.Sprintf("%s: HTTP %d %s", e.URL, e.Code, http.StatusText(e.Code))
	if e.Body != "" {
		msg += ": " + e.Body
	}
	return msg
}

type Client struct {
	creds     CredentialSource
	insecure  func(host string) bool
	userAgent string
	secure    *http.Client
	lax       *http.Client

	mu      sync.Mutex
	auth    map[string]cachedAuth
	schemes map[string]string // host -> scheme that worked
}

type cachedAuth struct {
	header  string
	expires time.Time
}

type Option func(*Client)

func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.secure = h } }

func WithInsecure(f func(host string) bool) Option { return func(c *Client) { c.insecure = f } }

func WithUserAgent(ua string) Option { return func(c *Client) { c.userAgent = ua } }

func NewClient(creds CredentialSource, opts ...Option) *Client {
	c := &Client{
		creds:     creds,
		insecure:  func(string) bool { return false },
		userAgent: "refresher",
		secure:    &http.Client{Timeout: 30 * time.Second},
		lax: &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // insecure registries only
		}},
		auth:    map[string]cachedAuth{},
		schemes: map[string]string{},
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

func (c *Client) Digest(ctx context.Context, ref Reference) (string, error) {
	if ref.Tag() == "" {
		return "", fmt.Errorf("%s has no tag", ref)
	}
	path := fmt.Sprintf("/v2/%s/manifests/%s", ref.Path(), ref.Tag())
	resp, err := c.request(ctx, http.MethodHead, ref, path)
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	if dg := resp.Header.Get("Docker-Content-Digest"); digestRE.MatchString(dg) {
		return dg, nil
	}
	resp, err = c.request(ctx, http.MethodGet, ref, path)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(resp.Body, 16<<20)); err != nil {
		return "", fmt.Errorf("%s: reading manifest: %w", ref, err)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

func (c *Client) request(ctx context.Context, method string, ref Reference, path string) (*http.Response, error) {
	host := ref.RegistryHost()
	header := c.cachedHeader(ref.Name())
	resp, err := c.send(ctx, method, host, path, header)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		challenges := ParseChallenges(resp.Header.Values("WWW-Authenticate"))
		resp.Body.Close()
		header, err = c.authorize(ctx, ref, challenges)
		if err != nil {
			return nil, err
		}
		if resp, err = c.send(ctx, method, host, path, header); err != nil {
			return nil, err
		}
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, statusError(resp)
	}
	return resp, nil
}

func statusError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	text := strings.Join(strings.Fields(string(body)), " ")
	u := resp.Request.URL
	return &StatusError{Code: resp.StatusCode, URL: u.Scheme + "://" + u.Host + u.Path, Body: text}
}

func (c *Client) send(ctx context.Context, method, host, path, authHeader string) (*http.Response, error) {
	c.mu.Lock()
	scheme := c.schemes[host]
	c.mu.Unlock()
	insecure := c.insecure(host)
	if scheme == "" {
		scheme = "https"
	}
	resp, err := c.do(ctx, method, scheme+"://"+host+path, authHeader, insecure)
	if err != nil && scheme == "https" && insecure && ctx.Err() == nil {
		// Docker falls back to plain HTTP for insecure registries.
		if resp2, err2 := c.do(ctx, method, "http://"+host+path, authHeader, true); err2 == nil {
			c.mu.Lock()
			c.schemes[host] = "http"
			c.mu.Unlock()
			return resp2, nil
		}
	}
	return resp, err
}

func (c *Client) do(ctx context.Context, method, rawURL, authHeader string, insecure bool) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
	if err != nil {
		return nil, err
	}
	for _, mt := range manifestMediaTypes {
		req.Header.Add("Accept", mt)
	}
	req.Header.Set("User-Agent", c.userAgent)
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	hc := c.secure
	if insecure {
		hc = c.lax
	}
	return hc.Do(req)
}

func (c *Client) cachedHeader(repo string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	a, ok := c.auth[repo]
	if !ok || (!a.expires.IsZero() && time.Now().After(a.expires)) {
		return ""
	}
	return a.header
}

func (c *Client) remember(repo, header string, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := cachedAuth{header: header}
	if ttl > 0 {
		a.expires = time.Now().Add(ttl)
	}
	c.auth[repo] = a
}

func (c *Client) authorize(ctx context.Context, ref Reference, challenges []Challenge) (string, error) {
	creds, credErr := c.creds.Credentials(ctx, ref)
	for _, ch := range challenges {
		switch ch.Scheme {
		case "bearer":
			realm := ch.Params["realm"]
			if realm == "" {
				return "", fmt.Errorf("%s: bearer challenge without realm", ref.RegistryHost())
			}
			scope := ch.Params["scope"]
			if scope == "" {
				scope = "repository:" + ref.Path() + ":pull"
			}
			token, ttl, err := c.fetchToken(ctx, ref, realm, ch.Params["service"], scope, creds)
			if err != nil {
				return "", withCredentialHint(err, credErr)
			}
			header := "Bearer " + token
			c.remember(ref.Name(), header, ttl)
			return header, nil
		case "basic":
			if creds.Username == "" {
				return "", withCredentialHint(fmt.Errorf("%s requires credentials; run `docker login %s` as the user refresher runs as", ref.RegistryHost(), ref.Domain()), credErr)
			}
			header := "Basic " + base64.StdEncoding.EncodeToString([]byte(creds.Username+":"+creds.Password))
			c.remember(ref.Name(), header, 0)
			return header, nil
		}
	}
	return "", fmt.Errorf("%s: unsupported authentication challenge", ref.RegistryHost())
}

func withCredentialHint(err, credErr error) error {
	if credErr != nil {
		return fmt.Errorf("%w (reading credentials also failed: %v)", err, credErr)
	}
	return err
}

func (c *Client) fetchToken(ctx context.Context, ref Reference, realm, service, scope string, creds Credentials) (string, time.Duration, error) {
	u, err := url.Parse(realm)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return "", 0, fmt.Errorf("%s: invalid token realm %q", ref.RegistryHost(), realm)
	}
	if u.Scheme == "http" && !c.insecure(ref.RegistryHost()) && !c.insecure(u.Host) {
		return "", 0, fmt.Errorf("%s: refusing to send credentials to plain-HTTP token realm %s", ref.RegistryHost(), realm)
	}
	var req *http.Request
	if creds.IdentityToken != "" {
		form := url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {creds.IdentityToken},
			"service":       {service},
			"scope":         {scope},
			"client_id":     {"refresher"},
		}
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, realm, strings.NewReader(form.Encode()))
		if err != nil {
			return "", 0, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		q := u.Query()
		if service != "" {
			q.Set("service", service)
		}
		q.Set("scope", scope)
		u.RawQuery = q.Encode()
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return "", 0, err
		}
		if creds.Username != "" {
			req.SetBasicAuth(creds.Username, creds.Password)
		}
	}
	req.Header.Set("User-Agent", c.userAgent)
	hc := c.secure
	if c.insecure(u.Host) || c.insecure(ref.RegistryHost()) {
		hc = c.lax
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("token request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("token request: %w", statusError(resp))
	}
	var tr struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tr); err != nil {
		return "", 0, fmt.Errorf("token response: %w", err)
	}
	token := tr.Token
	if token == "" {
		token = tr.AccessToken
	}
	if token == "" {
		return "", 0, errors.New("token response without a token")
	}
	ttl := time.Duration(tr.ExpiresIn) * time.Second
	if ttl < time.Minute {
		ttl = time.Minute // the spec's default is 60 s
	}
	return token, ttl - 10*time.Second, nil
}

type InsecurePolicy struct {
	hosts map[string]bool
	cidrs []*net.IPNet

	mu     sync.Mutex
	lookup map[string][]net.IP
}

// Without CIDRs, loopback is insecure, as in Docker.
func NewInsecurePolicy(hosts []string, cidrs []string) *InsecurePolicy {
	p := &InsecurePolicy{hosts: map[string]bool{}, lookup: map[string][]net.IP{}}
	for _, h := range hosts {
		p.hosts[h] = true
	}
	if len(cidrs) == 0 {
		cidrs = []string{"127.0.0.0/8", "::1/128"}
	}
	for _, c := range cidrs {
		if _, n, err := net.ParseCIDR(c); err == nil {
			p.cidrs = append(p.cidrs, n)
		}
	}
	return p
}

func (p *InsecurePolicy) Insecure(host string) bool {
	if p == nil {
		return false
	}
	if p.hosts[host] {
		return true
	}
	name := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		name = h
	}
	name = strings.Trim(name, "[]")
	if p.hosts[name] {
		return true
	}
	for _, ip := range p.resolve(name) {
		for _, n := range p.cidrs {
			if n.Contains(ip) {
				return true
			}
		}
	}
	return false
}

func (p *InsecurePolicy) resolve(name string) []net.IP {
	if ip := net.ParseIP(name); ip != nil {
		return []net.IP{ip}
	}
	if name == "localhost" {
		return []net.IP{net.IPv4(127, 0, 0, 1)}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if ips, ok := p.lookup[name]; ok {
		return ips
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	addrs, _ := net.DefaultResolver.LookupIPAddr(ctx, name)
	ips := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		ips = append(ips, a.IP)
	}
	p.lookup[name] = ips
	return ips
}
