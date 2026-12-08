package main

import (
	"context"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/jfhack/refresher/internal/config"
	"github.com/jfhack/refresher/internal/daemon"
)

func (a *App) cmdDaemon(args []string) error {
	if _, err := a.parse(a.newFlagSet("daemon"), args); err != nil {
		return err
	}
	d, err := a.newDeps()
	if err != nil {
		return err
	}
	store, err := d.store()
	if err != nil {
		return err
	}
	dm := daemon.New(daemon.Options{
		Loader:           config.NewLoader(d.paths),
		Config:           d.cfg,
		LogLevel:         d.level,
		Logger:           d.log,
		API:              d.docker,
		Commands:         d.runner,
		Store:            store,
		DockerHost:       d.host,
		Version:          a.version,
		LogLevelOverride: a.logLevel,
	})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	reload := make(chan struct{}, 1)
	go func() {
		for range hup {
			select {
			case reload <- struct{}{}:
			default: // a reload is already queued
			}
		}
	}()

	sources := "built-in defaults"
	if len(d.cfg.Sources) > 0 {
		sources = strings.Join(d.cfg.Sources, ",")
	}
	d.log.Info("starting refresher", "version", a.version, "config", sources, "state_dir", d.paths.StateDir, "docker_host", d.host)
	return dm.Run(ctx, reload)
}
