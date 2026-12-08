package state

import (
	"slices"
	"testing"
	"time"

	"github.com/jfhack/refresher/internal/compose"
)

func TestResetKeepsOnlyProjectsThatNeedTheirPlan(t *testing.T) {
	plan := &compose.Plan{Project: "x", WorkingDir: "/srv/x", ConfigFiles: []string{"/srv/x/compose.yml"}, Services: []string{"app"}}
	st := New()
	st.Image("docker.io/library/nginx:1.31").Observe("sha256:a", time.Now())
	st.Project("idle").PreviousImages = map[string]string{"docker.io/library/nginx:1.31": "sha256:old"}
	down := st.Project("down")
	down.Phase, down.TakenDown, down.Plan = PhaseFailed, true, plan
	cut := st.Project("cut")
	cut.Phase, cut.Plan = PhaseApplying, plan
	st.Project("failed").Phase = PhaseFailed

	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	kept := st.Reset(now)
	if !slices.Equal(kept, []string{"cut", "down"}) || !slices.Equal(st.ProjectNames(), kept) {
		t.Errorf("kept = %v, projects = %v; want cut and down", kept, st.ProjectNames())
	}
	if len(st.Images) != 0 || !st.ResetAt.Equal(now) || st.Version != Version {
		t.Errorf("after reset: images = %v, reset_at = %v, version = %d", st.Images, st.ResetAt, st.Version)
	}
	if st.Projects["down"].Plan != plan {
		t.Error("a kept project lost its plan")
	}
}
