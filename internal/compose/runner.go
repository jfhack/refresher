package compose

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type Runner struct {
	logger *slog.Logger
	binary string
}

func NewRunner(logger *slog.Logger) *Runner { return &Runner{logger: logger} }

func (r *Runner) WithBinary(binary string) *Runner {
	c := *r
	c.binary = binary
	return &c
}

type RunOptions struct {
	Dir     string
	Timeout time.Duration // 0 = none
	Attrs   []any
	Capture bool
	Silent  bool
}

type Result struct {
	Stdout, Stderr string
	ExitCode       int
}

// Run uses its own process group: only ctx or the timeout stop it (SIGTERM, then SIGKILL after 30s).
func (r *Runner) Run(ctx context.Context, argv []string, opts RunOptions) (Result, error) {
	if len(argv) == 0 {
		return Result{}, errors.New("empty command")
	}
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}
	bin := argv[0]
	if r.binary != "" {
		bin = r.binary
	}
	cmd := exec.CommandContext(ctx, bin, argv[1:]...)
	cmd.Dir = opts.Dir
	cmd.Env = os.Environ()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = 30 * time.Second

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return Result{}, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return Result{}, err
	}
	if err := cmd.Start(); err != nil {
		return Result{}, fmt.Errorf("starting %s: %w", argv[0], err)
	}
	var outBuf, errBuf bytes.Buffer
	var wg sync.WaitGroup
	wg.Add(2)
	go r.pump(&wg, stdout, "stdout", &outBuf, opts)
	go r.pump(&wg, stderr, "stderr", &errBuf, opts)
	wg.Wait()
	waitErr := cmd.Wait()

	res := Result{Stdout: outBuf.String(), Stderr: errBuf.String()}
	if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
	}
	if waitErr != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return res, fmt.Errorf("%s timed out after %s", argv[0]+" "+firstSubcommand(argv), opts.Timeout)
		}
		if ctx.Err() != nil {
			return res, fmt.Errorf("%s interrupted: %w", argv[0], ctx.Err())
		}
		return res, &ExitError{Code: res.ExitCode, Stderr: lastLines(res.Stderr, 5)}
	}
	return res, nil
}

type ExitError struct {
	Code   int
	Stderr string
}

func (e *ExitError) Error() string {
	if e.Stderr == "" {
		return fmt.Sprintf("exit status %d", e.Code)
	}
	return fmt.Sprintf("exit status %d: %s", e.Code, e.Stderr)
}

func (r *Runner) pump(wg *sync.WaitGroup, rd io.Reader, stream string, buf *bytes.Buffer, opts RunOptions) {
	defer wg.Done()
	sc := bufio.NewScanner(rd)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	level := slog.LevelInfo
	if opts.Silent {
		level = slog.LevelDebug
	}
	for sc.Scan() {
		line := sc.Text()
		buf.WriteString(line)
		buf.WriteByte('\n')
		if strings.TrimSpace(line) == "" || r.logger == nil {
			continue
		}
		attrs := append([]any{"stream", stream}, opts.Attrs...)
		r.logger.Log(context.Background(), level, line, attrs...)
	}
	_, _ = io.Copy(io.Discard, rd)
}

func (r *Runner) Preflight(ctx context.Context, p Plan, timeout time.Duration) (warnings []string, err error) {
	if err := r.CheckFiles(p); err != nil {
		return nil, err
	}
	res, err := r.Run(ctx, p.ConfigArgs(true), RunOptions{
		Dir: p.WorkingDir, Timeout: timeout, Capture: true, Silent: true,
		Attrs: []any{"project", p.Project},
	})
	warnings = UnsetVariableWarnings(res.Stderr)
	if err != nil {
		return warnings, fmt.Errorf("docker compose config: %w", err)
	}
	return warnings, nil
}

func (r *Runner) CheckFiles(p Plan) error {
	if err := p.Validate(); err != nil {
		return err
	}
	if st, err := os.Stat(p.WorkingDir); err != nil {
		return fmt.Errorf("working directory: %w", err)
	} else if !st.IsDir() {
		return fmt.Errorf("working directory %s is not a directory", p.WorkingDir)
	}
	for _, f := range p.ConfigFiles {
		if err := checkFile(f, "compose file"); err != nil {
			return err
		}
	}
	for _, f := range p.EnvFiles {
		if err := checkFile(f, "env file"); err != nil {
			return err
		}
	}
	return nil
}

func checkFile(path, what string) error {
	st, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("%s %s is not a regular file", what, path)
	}
	return nil
}

var logrusMsgRE = regexp.MustCompile(`msg=("(?:[^"\\]|\\.)*")`)

func UnsetVariableWarnings(stderr string) []string {
	var out []string
	for _, line := range strings.Split(stderr, "\n") {
		if !strings.Contains(line, "variable is not set") {
			continue
		}
		msg := strings.TrimSpace(line)
		if m := logrusMsgRE.FindStringSubmatch(line); m != nil {
			if s, err := strconv.Unquote(m[1]); err == nil {
				msg = s
			}
		}
		out = append(out, msg)
	}
	return out
}

func firstSubcommand(argv []string) string {
	for i := 1; i < len(argv); i++ {
		switch argv[i] {
		case "up", "down", "config", "pull", "build", "version":
			return argv[i]
		}
	}
	if len(argv) > 1 {
		return argv[1]
	}
	return ""
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.TrimSpace(strings.Join(lines, " | "))
}
