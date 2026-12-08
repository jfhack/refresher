package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/jfhack/refresher/internal/compose"
	"github.com/jfhack/refresher/internal/state"
)

func seedState(t *testing.T, dir string) *state.Store {
	t.Helper()
	s, err := state.NewStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(func(st *state.State) error {
		st.Image("docker.io/library/nginx:1.31").Observe("sha256:a", time.Now())
		st.Project("web").PreviousImages = map[string]string{"docker.io/library/nginx:1.31": "sha256:0123456789abcdef"}
		down := st.Project("db")
		down.Phase, down.TakenDown = state.PhaseFailed, true
		down.Plan = &compose.Plan{Project: "db", WorkingDir: "/srv/db", ConfigFiles: []string{"/srv/db/compose.yml"}, Services: []string{"db"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return s
}

func runApp(stdin string, args ...string) (code int, stdout, stderr string) {
	var out, errb bytes.Buffer
	a := NewApp(&out, &errb, "test")
	a.stdin = strings.NewReader(stdin)
	code = a.Run(args)
	return code, out.String(), errb.String()
}

func TestResetNeedsConfirmation(t *testing.T) {
	dir := t.TempDir()
	s := seedState(t, dir)
	code, out, errOut := runApp("n\n", "--state-dir", dir, "reset")
	if code != 1 || !strings.Contains(out, "[y/N]") || !strings.Contains(errOut, "nothing changed") {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, errOut)
	}
	if st, _ := s.Read(); len(st.Images) != 1 || len(st.Projects) != 2 {
		t.Errorf("state changed without confirmation: %+v", st)
	}
	if code, _, _ := runApp("y\n", "--state-dir", dir, "reset"); code != 0 {
		t.Errorf("reset confirmed with y: code %d", code)
	}
	if st, _ := s.Read(); len(st.Images) != 0 {
		t.Errorf("confirmed reset left images: %+v", st.Images)
	}
}

func TestResetKeepsConfigAndProjectsThatNeedTheirPlan(t *testing.T) {
	dir := t.TempDir()
	s := seedState(t, dir)
	code, out, errOut := runApp("", "--state-dir", dir, "reset", "--yes")
	if code != 0 {
		t.Fatalf("code %d, stderr %q", code, errOut)
	}
	for _, want := range []string{"forgot 1 image(s) and 1 project(s)", "Kept db:", "sha256:0123456789ab (nginx:1.31 in web)"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	st, err := s.Read()
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Images) != 0 || st.ResetAt.IsZero() || st.Projects["web"] != nil || st.Projects["db"] == nil || st.Projects["db"].Plan == nil {
		t.Errorf("after reset: %+v", st)
	}

	empty := t.TempDir()
	if code, out, _ := runApp("", "--state-dir", empty, "reset", "--yes"); code != 0 || !strings.Contains(out, "nothing to reset") {
		t.Errorf("no state: code %d, %q", code, out)
	}
}
