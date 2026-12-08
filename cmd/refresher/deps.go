package main

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"

	"github.com/jfhack/refresher/internal/compose"
	"github.com/jfhack/refresher/internal/config"
	"github.com/jfhack/refresher/internal/daemon"
	"github.com/jfhack/refresher/internal/dockerapi"
	"github.com/jfhack/refresher/internal/scheduler"
	"github.com/jfhack/refresher/internal/state"
)

type deps struct {
	cfg       *config.Config
	paths     config.Paths
	log       *slog.Logger
	level     *slog.LevelVar
	host      string
	docker    *dockerapi.Client
	inventory *daemon.Inventory
	runner    *compose.Runner
}

func (a *App) newDeps() (*deps, error) {
	cfg, paths, err := a.loadConfig()
	if err != nil {
		return nil, err
	}
	log, level := a.newLogger(cfg)
	host := dockerapi.HostFromEnv()
	docker, err := dockerapi.NewClient(host)
	if err != nil {
		return nil, err
	}
	return &deps{
		cfg:       cfg,
		paths:     paths,
		log:       log,
		level:     level,
		host:      host,
		docker:    docker,
		inventory: daemon.NewInventory(docker),
		runner:    compose.NewRunner(log),
	}, nil
}

func (d *deps) resolver() *daemon.Resolver {
	return daemon.NewResolver(d.cfg, d.docker, daemon.NewBuildInspector(d.runner))
}

func (d *deps) store() (*state.Store, error) { return state.NewStore(d.paths.StateDir, d.log) }

// readState returns nil if there is no state yet; it never creates the directory.
func readState(dir string) (*state.State, string, error) {
	path := dir + "/state.json"
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, path, nil
	}
	s, err := state.NewStore(dir, nil)
	if err != nil {
		return nil, path, err
	}
	st, err := s.Read()
	return st, path, err
}

func (d *deps) redeployer(store *state.Store) (*daemon.Redeployer, *daemon.Puller, *daemon.Builder) {
	j := daemon.NewJanitor(d.docker, store, d.log)
	clock := scheduler.SystemClock{}
	return daemon.NewRedeployer(d.docker, d.inventory, d.runner, store, j, d.log, clock),
		daemon.NewPuller(d.docker, d.runner, store, j, d.log, clock),
		daemon.NewBuilder(d.docker, d.runner, store, j, d.log, clock)
}
