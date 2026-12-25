// Package startup wires up the collector: the command line, storage, and the
// HTTP server that receives reports from mini-bot agents.
//
// The binary is both the server and the tool for looking at what the server
// collected. app.go declares its commands and flags; this file runs them.
package startup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"time"

	jcli "github.com/jackgraver/j-cli"

	"vpsm-collector/internal/cli"
	"vpsm-collector/internal/client"
	"vpsm-collector/internal/config"
	"vpsm-collector/internal/pull"
	"vpsm-collector/internal/query"
	"vpsm-collector/internal/storage"
)

// Version is the collector's own version, distinct from protocol.Version.
const Version = "0.1.0"

// DefaultWatchInterval matches a typical agent sampling interval: redrawing
// much faster than reports arrive just burns cycles on identical frames.
const DefaultWatchInterval = 5 * time.Second

// Run executes the command line and exits the process.
func Run() {
	app, err := newApp()
	if err != nil {
		fmt.Fprintf(os.Stderr, "vpsm-collector: %v\n", err)
		os.Exit(1)
	}
	app.Main()
}

func serve(ctx context.Context, c *jcli.Call, o *serveOpts) error {
	cfg := config.Config{
		Addr:           o.Addr,
		DBPath:         o.DBPath,
		Token:          o.Token,
		AllowAnonymous: o.AllowAnonymous,
		Retention:      time.Duration(o.Retention),
		PruneInterval:  o.PruneInterval,
	}
	if err := cfg.Validate(); err != nil {
		return err
	}

	level := slog.LevelInfo
	if o.Verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(c.Stderr, &slog.HandlerOptions{Level: level}))

	return cli.Serve(ctx, cfg, log)
}

func status(ctx context.Context, c *jcli.Call, o *displayOpts) error {
	src, closeSrc, err := pulledSource(ctx, o, c.Stderr)
	if err != nil {
		return err
	}
	defer closeSrc()
	return cli.Status(ctx, src, c.Stdout, o.History)
}

func host(ctx context.Context, c *jcli.Call, o *displayOpts) error {
	src, closeSrc, err := pulledSource(ctx, o, c.Stderr)
	if err != nil {
		return err
	}
	defer closeSrc()
	return cli.Host(ctx, src, c.Stdout, c.Args[0], o.History)
}

// watch redraws the overview until interrupted.
func watch(ctx context.Context, c *jcli.Call, o *watchOpts) error {
	src, store, closeSrc, err := openSource(&o.displayOpts)
	if err != nil {
		return err
	}
	defer closeSrc()

	var header func() string
	if targets := o.targets(); len(targets) > 0 {
		// The screen is redrawn wholesale, so session failures go in the
		// header rather than to a log that would be painted over.
		quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
		followers := cli.StartFollowing(ctx, store, targets, o.pullOptions(quiet), quiet)
		header = followers.Status
	}

	return cli.Watch(ctx, src, c.Stdout, o.History, o.Interval, header)
}

func (o *agentOpts) pullOptions(log *slog.Logger) pull.Options {
	return pull.Options{AgentCommand: o.AgentCommand, Log: log}
}

// pulledSource is openSource, brought up to date first if o says to pull.
func pulledSource(ctx context.Context, o *displayOpts, stderr io.Writer) (query.Source, func(), error) {
	src, store, closeSrc, err := openSource(o)
	if err != nil {
		return nil, nil, err
	}
	if err := pullFirst(ctx, o, store, stderr); err != nil {
		closeSrc()
		return nil, nil, err
	}
	return src, closeSrc, nil
}

// pullFirst brings the database up to date before a one-shot view. Hosts
// that cannot be reached are reported and the view is shown anyway: their
// rows are graded stale, which is itself the answer.
func pullFirst(ctx context.Context, o *displayOpts, store *storage.Store, stderr io.Writer) error {
	targets := o.targets()
	if len(targets) == 0 {
		return nil
	}
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	if err := cli.PullAll(ctx, store, targets, o.pullOptions(log), stderr); err != nil {
		fmt.Fprintf(stderr, "showing what was already stored: %v\n", err)
	}
	if err := cli.Prune(ctx, store, time.Duration(o.Retention)); err != nil {
		return err
	}
	fmt.Fprintln(stderr)
	return nil
}

// pullCommand fetches from agents and stores what they send, without
// displaying it.
func pullCommand(ctx context.Context, c *jcli.Call, o *pullOpts) error {
	targets := c.Args
	if len(targets) == 0 {
		// Read here because pull has no -pull flag to declare it on.
		targets = config.SplitTargets(os.Getenv("VPSM_PULL"))
	}
	if len(targets) == 0 {
		return errors.New("no agents to pull from: name one, e.g. `pull jack@203.0.113.7`, or set VPSM_PULL")
	}

	level := slog.LevelWarn
	if o.Verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(c.Stderr, &slog.HandlerOptions{Level: level}))

	store, err := storage.Open(o.DBPath)
	if err != nil {
		return err
	}
	defer store.Close()
	if err := cli.Prune(ctx, store, time.Duration(o.Retention)); err != nil {
		return err
	}

	if !o.Follow {
		return cli.PullAll(ctx, store, targets, o.pullOptions(log), c.Stdout)
	}

	followers := cli.StartFollowing(ctx, store, targets, o.pullOptions(log), log)
	fmt.Fprintf(c.Stderr, "following %s into %s; ctrl-c to stop\n", strings.Join(targets, ", "), o.DBPath)
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	last := ""
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if status := followers.Status(); status != last {
				fmt.Fprintln(c.Stderr, status)
				last = status
			}
			if err := cli.Prune(ctx, store, time.Duration(o.Retention)); err != nil && ctx.Err() == nil {
				log.Error("prune", slog.Any("err", err))
			}
		}
	}
}

// openSource resolves where the display commands read from: a remote
// collector if asked, otherwise the local database. The store is returned
// separately (nil for a remote) because pulling writes to it.
func openSource(o *displayOpts) (query.Source, *storage.Store, func(), error) {
	if o.Remote != "" {
		if len(o.targets()) > 0 {
			return nil, nil, nil, errors.New("-pull stores into the local database and cannot be combined with -remote")
		}
		c, err := client.New(o.Remote, o.Token)
		if err != nil {
			return nil, nil, nil, err
		}
		return c, nil, func() {}, nil
	}

	// storage.Open would happily create an empty database here, which would
	// report "no hosts" for what is really a wrong path. Pulling is the
	// exception: then an empty database is about to be filled.
	if _, err := os.Stat(o.DBPath); errors.Is(err, fs.ErrNotExist) && len(o.targets()) == 0 {
		return nil, nil, nil, fmt.Errorf("no database at %s: pull from an agent with `pull` or -pull, "+
			"start the collector with `serve`, or point somewhere else with -db or -remote", o.DBPath)
	}

	store, err := storage.Open(o.DBPath)
	if err != nil {
		return nil, nil, nil, err
	}
	return store, store, func() { store.Close() }, nil
}
