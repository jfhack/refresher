//go:build live

// Live checks against public registries (needs internet):
//
//	REFRESHER_LIVE_EXPECT="busybox:1.37=sha256:..." go test -tags live ./internal/registry/
package registry

import (
	"context"
	"os"
	"strings"
	"testing"
)

func TestLiveDockerHubDigest(t *testing.T) {
	c := NewClient(NewDockerConfigStore(DockerConfigPath()))
	for _, pair := range strings.Fields(os.Getenv("REFRESHER_LIVE_EXPECT")) {
		ref, want, _ := strings.Cut(pair, "=")
		got, err := c.Digest(context.Background(), MustParseReference(ref))
		if err != nil {
			t.Fatalf("%s: %v", ref, err)
		}
		if want != "" && got != want {
			t.Errorf("%s: registry says %s, local RepoDigests say %s", ref, got, want)
		}
		t.Logf("%s -> %s", ref, got)
	}
}
