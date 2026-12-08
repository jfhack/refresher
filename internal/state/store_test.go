package state

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jfhack/refresher/internal/compose"
)

func TestUpdateWritesAtomicallyAndSkipsNoops(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	_, err = s.Update(func(st *State) error {
		img := st.Image("docker.io/library/nginx:1.31")
		img.Observe("sha256:a", t0)
		p := st.Project("web")
		p.Phase = PhaseApplying
		p.Plan = &compose.Plan{Project: "web", WorkingDir: "/srv/web", ConfigFiles: []string{"/srv/web/compose.yml"}, Mode: compose.ModeFull, Services: []string{"app"}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("state file is not JSON: %v", err)
	}
	if !strings.Contains(string(raw), `"remote_digest": "sha256:a"`) || !strings.Contains(string(raw), `"changed_at": "2026-01-01T00:00:00Z"`) {
		t.Errorf("unexpected encoding:\n%s", raw)
	}
	if st, _ := os.Stat(s.Path()); st.Mode().Perm() != 0o600 {
		t.Errorf("state file mode = %v", st.Mode().Perm())
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".state-") {
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}

	info1, _ := os.Stat(s.Path())
	time.Sleep(20 * time.Millisecond)
	if _, err := s.Update(func(*State) error { return nil }); err != nil {
		t.Fatal(err)
	}
	info2, _ := os.Stat(s.Path())
	if !info1.ModTime().Equal(info2.ModTime()) {
		t.Error("a no-op update must not rewrite the file")
	}

	st, err := s.Read()
	if err != nil {
		t.Fatal(err)
	}
	if st.Projects["web"].Phase != PhaseApplying || st.Projects["web"].Plan.Services[0] != "app" {
		t.Errorf("round trip lost data: %+v", st.Projects["web"])
	}
}

func TestUpdateErrorDoesNotWrite(t *testing.T) {
	s, _ := NewStore(t.TempDir(), nil)
	boom := errors.New("boom")
	if _, err := s.Update(func(st *State) error { st.Project("x"); return boom }); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(s.Path()); !os.IsNotExist(err) {
		t.Error("failed update must not write")
	}
}

func TestCorruptStateIsMovedAside(t *testing.T) {
	dir := t.TempDir()
	s, _ := NewStore(dir, nil)
	os.WriteFile(s.Path(), []byte(`{"version":1,"images":{`), 0o600)
	if _, err := s.Read(); err == nil {
		t.Error("Read must report a corrupt file")
	}
	st, err := s.Update(func(st *State) error { st.Project("web"); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Images) != 0 || st.Projects["web"] == nil {
		t.Errorf("fresh state expected: %+v", st)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "state.json.corrupt-*"))
	if len(matches) != 1 {
		t.Errorf("corrupt file not moved aside: %v", matches)
	}

	os.WriteFile(s.Path(), []byte(`{"version":99}`), 0o600)
	if _, err := s.Update(func(*State) error { return nil }); err != nil {
		t.Fatal(err)
	}
	matches, _ = filepath.Glob(filepath.Join(dir, "state.json.corrupt-*"))
	if len(matches) < 1 {
		t.Error("unknown version must be treated as corrupt")
	}
}

func TestConcurrentUpdatesDontLoseWrites(t *testing.T) {
	dir := t.TempDir()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, _ := NewStore(dir, nil) // separate store = separate lock fd, like separate processes
			_, err := s.Update(func(st *State) error {
				st.Project("p").Failures++
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	s, _ := NewStore(dir, nil)
	st, _ := s.Read()
	if got := st.Projects["p"].Failures; got != 20 {
		t.Errorf("failures = %d, want 20 (lost updates)", got)
	}
}

func TestApplyLock(t *testing.T) {
	dir := t.TempDir()
	a, _ := NewStore(dir, nil)
	b, _ := NewStore(dir, nil)
	release, err := a.TryLockApply()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.TryLockApply(); !errors.Is(err, ErrBusy) {
		t.Fatalf("second TryLockApply = %v, want ErrBusy", err)
	}
	if _, err := b.Read(); err != nil {
		t.Fatalf("Read while apply.lock is held: %v", err)
	}
	release()
	release2, err := b.TryLockApply()
	if err != nil {
		t.Fatalf("after release: %v", err)
	}
	release2()
}
