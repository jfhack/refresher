package registry

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type Credentials struct {
	Username      string
	Password      string
	IdentityToken string // OAuth2 refresh token (helpers return Username "<token>")
}

func (c Credentials) IsZero() bool {
	return c.Username == "" && c.Password == "" && c.IdentityToken == ""
}

type CredentialSource interface {
	Credentials(ctx context.Context, ref Reference) (Credentials, error)
}

func DockerConfigPath() string {
	if d := os.Getenv("DOCKER_CONFIG"); d != "" {
		return filepath.Join(d, "config.json")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".docker", "config.json")
}

type DockerConfigStore struct {
	path      string
	runHelper func(ctx context.Context, binary, serverURL string) ([]byte, error)
	lookPath  func(name string) (string, error)
}

func NewDockerConfigStore(path string) *DockerConfigStore {
	return &DockerConfigStore{path: path, runHelper: runCredentialHelper, lookPath: exec.LookPath}
}

type dockerConfigFile struct {
	Auths       map[string]authEntry `json:"auths"`
	CredsStore  string               `json:"credsStore"`
	CredHelpers map[string]string    `json:"credHelpers"`
}

type authEntry struct {
	Auth          string `json:"auth"`
	Username      string `json:"username"`
	Password      string `json:"password"`
	IdentityToken string `json:"identitytoken"`
}

func (s *DockerConfigStore) load() (*dockerConfigFile, error) {
	var cfg dockerConfigFile
	if s.path == "" {
		return &cfg, nil
	}
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return &cfg, nil
	}
	if err != nil {
		return nil, fmt.Errorf("docker config: %w", err)
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("docker config %s: %w", s.path, err)
	}
	return &cfg, nil
}

func (s *DockerConfigStore) Credentials(ctx context.Context, ref Reference) (Credentials, error) {
	cfg, err := s.load()
	if err != nil {
		return Credentials{}, err
	}
	keys := ref.AuthKeys()
	helper := ""
	for _, k := range ref.helperKeys() {
		if h := cfg.CredHelpers[k]; h != "" {
			helper = h
			break
		}
	}
	if helper == "" {
		helper = cfg.CredsStore
	}
	var helperErr error
	if helper != "" {
		creds, found, err := s.fromHelper(ctx, helper, ref.HelperServerURL())
		if err != nil {
			helperErr = err
		} else if found {
			return creds, nil
		}
	}
	for _, k := range keys {
		if e, ok := cfg.Auths[k]; ok {
			if c, err := e.credentials(); err != nil {
				return Credentials{}, fmt.Errorf("docker config auths[%q]: %w", k, err)
			} else if !c.IsZero() {
				return c, nil
			}
		}
	}
	return Credentials{}, helperErr
}

func (e authEntry) credentials() (Credentials, error) {
	c := Credentials{Username: e.Username, Password: e.Password, IdentityToken: e.IdentityToken}
	if e.Auth != "" {
		raw, err := base64.StdEncoding.DecodeString(e.Auth)
		if err != nil {
			return Credentials{}, errors.New("auth is not valid base64")
		}
		user, pass, ok := strings.Cut(string(raw), ":")
		if !ok {
			return Credentials{}, errors.New("auth is not user:password")
		}
		c.Username, c.Password = user, pass
	}
	return c, nil
}

func (s *DockerConfigStore) fromHelper(ctx context.Context, helper, serverURL string) (Credentials, bool, error) {
	bin, err := s.lookPath("docker-credential-" + helper)
	if err != nil {
		return Credentials{}, false, nil // configured but not installed: anonymous
	}
	out, err := s.runHelper(ctx, bin, serverURL)
	if err != nil {
		if strings.Contains(strings.ToLower(string(out)), "credentials not found") {
			return Credentials{}, false, nil
		}
		return Credentials{}, false, fmt.Errorf("docker-credential-%s get: %w", helper, err)
	}
	var resp struct {
		Username string `json:"Username"`
		Secret   string `json:"Secret"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return Credentials{}, false, fmt.Errorf("docker-credential-%s get: bad answer: %w", helper, err)
	}
	if resp.Username == "<token>" {
		return Credentials{IdentityToken: resp.Secret}, true, nil
	}
	c := Credentials{Username: resp.Username, Password: resp.Secret}
	return c, !c.IsZero(), nil
}

func runCredentialHelper(ctx context.Context, binary, serverURL string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "get")
	cmd.Stdin = strings.NewReader(serverURL)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stdout.String() + " " + stderr.String())
		return stdout.Bytes(), fmt.Errorf("%w: %s", err, msg)
	}
	return stdout.Bytes(), nil
}
