package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"sort"
	"strings"

	"github.com/jfhack/refresher/internal/config"
)

type App struct {
	stdin          io.Reader
	stdout, stderr io.Writer
	version        string

	configFile string
	stateDir   string
	logLevel   string

	commands map[string]command
}

type command struct {
	summary string
	run     func(args []string) error
}

type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string { return e.err.Error() }
func (e *exitError) Unwrap() error { return e.err }

func usageError(format string, args ...any) error {
	return &exitError{code: 2, err: fmt.Errorf(format, args...)}
}

func NewApp(stdout, stderr io.Writer, version string) *App {
	a := &App{stdin: os.Stdin, stdout: stdout, stderr: stderr, version: version}
	a.commands = map[string]command{
		"daemon":  {"run the service (used by systemd)", a.cmdDaemon},
		"status":  {"show tracked images, pending projects, timers and failures", a.cmdStatus},
		"check":   {"show what a redeploy of <project> would run, and validate it", a.cmdCheck},
		"apply":   {"redeploy <project> now, ignoring stable/window/backoff", a.cmdApply},
		"reset":   {"forget the state (timers, failures, rollback IDs); keeps the configuration", a.cmdReset},
		"config":  {"print the effective merged configuration", a.cmdConfig},
		"version": {"print the version", a.cmdVersion},
	}
	return a
}

func (a *App) Run(args []string) int {
	fs := a.newFlagSet("refresher")
	fs.Usage = a.usage
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	rest := fs.Args()
	if len(rest) == 0 {
		a.usage()
		return 2
	}
	cmd, ok := a.commands[rest[0]]
	if !ok {
		if rest[0] == "help" {
			a.usage()
			return 0
		}
		fmt.Fprintf(a.stderr, "refresher: unknown command %q\n\n", rest[0])
		a.usage()
		return 2
	}
	if err := cmd.run(rest[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		var ee *exitError
		if errors.As(err, &ee) {
			if ee.err != nil && ee.err.Error() != "" {
				fmt.Fprintf(a.stderr, "refresher %s: %v\n", rest[0], ee.err)
			}
			return ee.code
		}
		fmt.Fprintf(a.stderr, "refresher %s: %v\n", rest[0], err)
		return 1
	}
	return 0
}

func (a *App) usage() {
	fmt.Fprintf(a.stderr, "Usage: refresher [--config FILE] [--state-dir DIR] [--log-level LEVEL] <command> [args]\n\nCommands:\n")
	names := make([]string, 0, len(a.commands))
	for n := range a.commands {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(a.stderr, "  %-8s %s\n", n, a.commands[n].summary)
	}
	fmt.Fprintf(a.stderr, "\nRun 'refresher <command> -h' for the command's flags.\n")
}

func (a *App) newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	fs.StringVar(&a.configFile, "config", a.configFile, "config file (default: by user, see README)")
	fs.StringVar(&a.stateDir, "state-dir", a.stateDir, "state directory (default: by user, see README)")
	fs.StringVar(&a.logLevel, "log-level", a.logLevel, "debug, info, warn or error (overrides log_level)")
	return fs
}

func (a *App) parse(fs *flag.FlagSet, args []string, positional ...string) ([]string, error) {
	fs.Usage = func() {
		fmt.Fprintf(a.stderr, "Usage: refresher %s [flags]", fs.Name())
		for _, p := range positional {
			fmt.Fprintf(a.stderr, " <%s>", p)
		}
		fmt.Fprintf(a.stderr, "\n\nFlags:\n")
		fs.PrintDefaults()
	}
	// Allow flags after positional arguments ("check web --config x").
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
	if len(pos) != len(positional) {
		fs.Usage()
		if len(positional) == 0 {
			return nil, usageError("unexpected argument %q", strings.Join(pos, " "))
		}
		return nil, usageError("expected %d argument(s): %s", len(positional), strings.Join(positional, " "))
	}
	return pos, nil
}

func (a *App) paths() (config.Paths, error) {
	p, err := config.DefaultPaths()
	if err != nil && (a.configFile == "" || a.stateDir == "") {
		return config.Paths{}, err
	}
	return p.WithConfigFile(a.configFile).WithStateDir(a.stateDir), nil
}

func (a *App) loadConfig() (*config.Config, config.Paths, error) {
	p, err := a.paths()
	if err != nil {
		return nil, p, err
	}
	cfg, err := config.NewLoader(p).Load()
	if err != nil {
		return nil, p, err
	}
	if a.logLevel != "" {
		if _, err := config.ParseLogLevel(a.logLevel); err != nil {
			return nil, p, usageError("--log-level: %v", err)
		}
		cfg.LogLevel = a.logLevel
	}
	return cfg, p, nil
}

func (a *App) newLogger(cfg *config.Config) (*slog.Logger, *slog.LevelVar) {
	level := new(slog.LevelVar)
	level.Set(cfg.SlogLevel())
	opts := &slog.HandlerOptions{Level: level}
	if cfg.LogFormat == "json" {
		return slog.New(slog.NewJSONHandler(a.stderr, opts)), level
	}
	return slog.New(slog.NewTextHandler(a.stderr, opts)), level
}

func (a *App) cmdVersion(args []string) error {
	if _, err := a.parse(a.newFlagSet("version"), args); err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "refresher %s (%s %s/%s)\n", a.version, runtime.Version(), runtime.GOOS, runtime.GOARCH)
	return nil
}

func (a *App) cmdConfig(args []string) error {
	if _, err := a.parse(a.newFlagSet("config"), args); err != nil {
		return err
	}
	cfg, p, err := a.loadConfig()
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "# Effective configuration.\n")
	if len(cfg.Sources) == 0 {
		fmt.Fprintf(a.stdout, "# Sources: built-in defaults only (%s not found)\n", p.ConfigFile)
	} else {
		fmt.Fprintf(a.stdout, "# Sources, later wins: built-in defaults, %s\n", strings.Join(cfg.Sources, ", "))
	}
	if cfg.AllowLabels {
		fmt.Fprintf(a.stdout, "# Compose labels (refresher.stable/window/mode) override this per project;\n# per service, refresher.enable=true overrides exclude_images and refresher.rebuild overrides rebuild.\n")
	}
	fmt.Fprintf(a.stdout, "# State directory: %s\n\n", p.StateDir)
	return cfg.Encode(a.stdout)
}
