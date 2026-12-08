package state

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

var ErrBusy = errors.New("another refresher process is redeploying or pulling")

type Store struct {
	dir string
	log *slog.Logger
	now func() time.Time
}

func NewStore(dir string, log *slog.Logger) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("state directory: %w", err)
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Store{dir: dir, log: log, now: time.Now}, nil
}

func (s *Store) Dir() string { return s.dir }

func (s *Store) Path() string { return filepath.Join(s.dir, "state.json") }

func (s *Store) Read() (*State, error) {
	l, err := lockFile(filepath.Join(s.dir, "lock"), syscall.LOCK_SH)
	if err != nil {
		return nil, err
	}
	defer l.unlock()
	st, _, err := s.load(false)
	return st, err
}

func (s *Store) Update(fn func(*State) error) (*State, error) {
	l, err := lockFile(filepath.Join(s.dir, "lock"), syscall.LOCK_EX)
	if err != nil {
		return nil, err
	}
	defer l.unlock()
	st, before, err := s.load(true)
	if err != nil {
		return nil, err
	}
	if err := fn(st); err != nil {
		return st, err
	}
	after, err := json.Marshal(st)
	if err != nil {
		return st, err
	}
	if bytes.Equal(before, after) {
		return st, nil
	}
	st.UpdatedAt = s.now().UTC()
	return st, s.save(st)
}

func (s *Store) load(repair bool) (*State, []byte, error) {
	raw, err := os.ReadFile(s.Path())
	if errors.Is(err, fs.ErrNotExist) {
		st := New()
		b, _ := json.Marshal(st)
		return st, b, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("reading state: %w", err)
	}
	st := New()
	decodeErr := json.Unmarshal(raw, st)
	if decodeErr == nil && st.Version != Version {
		decodeErr = fmt.Errorf("unsupported state version %d", st.Version)
	}
	if decodeErr != nil {
		if !repair {
			return nil, nil, fmt.Errorf("state file %s is corrupt: %w", s.Path(), decodeErr)
		}
		bad := fmt.Sprintf("%s.corrupt-%s", s.Path(), s.now().UTC().Format("20060102T150405Z"))
		if err := os.Rename(s.Path(), bad); err != nil {
			return nil, nil, fmt.Errorf("state file is corrupt (%v) and can't be moved aside: %w", decodeErr, err)
		}
		s.log.Warn("state file was corrupt; moved it aside and starting fresh (stable timers restart)", "error", decodeErr, "moved_to", bad)
		st = New()
		b, _ := json.Marshal(st)
		return st, b, nil
	}
	st.normalize()
	// Update compares against this re-encoded form, so a no-op doesn't write.
	b, _ := json.Marshal(st)
	return st, b, nil
}

func (s *Store) save(st *State) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, ".state-*.json")
	if err != nil {
		return fmt.Errorf("writing state: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return fmt.Errorf("writing state: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("writing state: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("writing state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("writing state: %w", err)
	}
	if err := os.Rename(tmp.Name(), s.Path()); err != nil {
		return fmt.Errorf("writing state: %w", err)
	}
	d, err := os.Open(s.dir)
	if err != nil {
		return fmt.Errorf("writing state: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("writing state: syncing directory: %w", err)
	}
	return nil
}

func (s *Store) TryLockApply() (release func(), err error) {
	l, err := lockFile(filepath.Join(s.dir, "apply.lock"), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, ErrBusy
	}
	if err != nil {
		return nil, err
	}
	return l.unlock, nil
}

func (s *Store) LockApply(ctx context.Context, onWait func()) (release func(), err error) {
	waited := false
	for {
		release, err := s.TryLockApply()
		if !errors.Is(err, ErrBusy) {
			return release, err
		}
		if !waited && onWait != nil {
			onWait()
		}
		waited = true
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

type fileLock struct{ f *os.File }

func lockFile(path string, how int) (*fileLock, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	for {
		err = syscall.Flock(int(f.Fd()), how)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, err
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return &fileLock{f: f}, nil
}

func (l *fileLock) unlock() {
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	l.f.Close()
}
