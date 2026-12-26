package startup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	jcli "github.com/jackgraver/j-cli"

	"j-mon/internal/config"
	"j-mon/internal/logs"
	"j-mon/internal/pull"
)

const intro = "j-mon " + Version + " — metrics and logs from your servers."

const pullDetails = `Targets are ssh destinations (user@host, or a ~/.ssh/config alias), or "local"
to run the agent on this machine. With none given, J_MON_PULL is used.`

func outro() string {
	return fmt.Sprintf(`The metrics commands read the SQLite file directly by default, or a remote
collector's API with -remote. With -pull (or J_MON_PULL) they fetch from the
agents over SSH first, and watch keeps a live session open to each.

Environment:
  J_MON_ADDR       Listen address for serve (default %s)
  J_MON_DB         SQLite path (default %s)
  J_MON_TOKEN      Shared bearer token for agents and readers
  J_MON_REMOTE     Collector URL for the metrics commands
  J_MON_RETENTION  How long to keep samples, e.g. 720h (default %s)
  J_MON_PULL       Agents to pull from: ssh destinations, comma-separated
  J_MON_AGENT_CMD  Command run on the agent host (default "%s")`,
		config.DefaultAddr, config.DefaultDBPath(), config.DefaultRetention, pull.DefaultAgentCommand)
}

type dbOpts struct {
	DBPath string `flag:"db" env:"J_MON_DB" value:"path" help:"path to the SQLite database"`
}

type agentOpts struct {
	AgentCommand string    `flag:"agent-cmd" env:"J_MON_AGENT_CMD" value:"command" help:"command run on the agent host"`
	Retention    retention `flag:"retention" env:"J_MON_RETENTION" value:"duration" help:"how long to keep samples after a pull; 0 keeps them forever"`
}

type serveOpts struct {
	Addr string `flag:"addr" env:"J_MON_ADDR" value:"host:port" help:"listen address"`
	dbOpts
	Token          string        `flag:"token" env:"J_MON_TOKEN" secret:"true" help:"shared bearer token agents must present"`
	AllowAnonymous bool          `flag:"allow-anonymous" help:"serve without authentication (not for public networks)"`
	Retention      retention     `flag:"retention" env:"J_MON_RETENTION" value:"duration" help:"how long to keep samples; 0 keeps them forever"`
	PruneInterval  time.Duration `flag:"prune-interval" help:"how often to sweep expired samples"`
	Verbose        bool          `flag:"v" help:"log at debug level"`
}

type pullOpts struct {
	dbOpts
	agentOpts
	Follow  bool `flag:"follow" help:"stay connected and store samples as they are taken, until interrupted"`
	Verbose bool `flag:"v" help:"log at debug level"`
}

type displayOpts struct {
	dbOpts
	Remote  string `flag:"remote" env:"J_MON_REMOTE" value:"url" help:"read a remote collector's API instead of -db"`
	Token   string `flag:"token" env:"J_MON_TOKEN" secret:"true" help:"bearer token for -remote"`
	History int    `flag:"history" help:"samples of history to read per host"`
	// Pull is not a []string because lists may also be split at spaces, on
	// the command line too: see config.SplitTargets.
	Pull string `flag:"pull" env:"J_MON_PULL" value:"targets" help:"agents to pull from over SSH first, comma-separated (user@host, or \"local\")"`
	agentOpts
}

func (o *displayOpts) targets() []string { return config.SplitTargets(o.Pull) }

type watchOpts struct {
	displayOpts
	Interval time.Duration `flag:"interval" help:"how often to redraw"`
}

// retention is a duration that can't be negative: that would put the prune
// cutoff in the future and delete every sample.
type retention time.Duration

func (r *retention) Set(s string) error {
	d, err := time.ParseDuration(s)
	if err != nil {
		return errors.New("want a duration like 720h, or 0")
	}
	if d < 0 {
		return errors.New("it is negative")
	}
	*r = retention(d)
	return nil
}

func (r *retention) String() string { return time.Duration(*r).String() }

type command = jcli.Command[*jcli.Call]

func newApp(stdin *os.File) (*jcli.App[*jcli.Call], error) {
	db := dbOpts{DBPath: config.DefaultDBPath()}
	agent := agentOpts{AgentCommand: pull.DefaultAgentCommand, Retention: retention(config.DefaultRetention)}
	display := displayOpts{dbOpts: db, History: config.DefaultHistory, agentOpts: agent}

	const (
		metrics   = "Metrics"
		logGroup  = "Logs"
		collector = "Collecting"
		other     = "Other"
	)
	table, err := jcli.NewTable("j-mon", []string{metrics, logGroup, collector, other},
		jcli.NewCommand(command{Name: "status", Group: metrics, Interrupt: true,
			Summary: "Print a one-line-per-host overview of the fleet."}, display, status),
		jcli.NewCommand(command{Name: "watch", Group: metrics, Interrupt: true,
			Summary: "Redraw the overview on an interval (live view)."},
			watchOpts{displayOpts: display, Interval: DefaultWatchInterval}, watch),
		jcli.NewCommand(command{Name: "host", Group: metrics, Args: "<id>", MinArgs: 1, MaxArgs: 1, Interrupt: true,
			Summary: "Print everything known about one host."}, display, host),
		logs.Command(logGroup, Version, stdin),
		jcli.NewCommand(command{Name: "pull", Group: collector, Args: "[target...]", MaxArgs: jcli.Unlimited, Interrupt: true,
			Summary: "Fetch spooled samples from agents over SSH.", Details: pullDetails},
			pullOpts{dbOpts: db, agentOpts: agent}, pullCommand),
		jcli.NewCommand(command{Name: "serve", Group: collector, Interrupt: true,
			Summary: "Receive OpenTelemetry metrics over HTTP."},
			serveOpts{Addr: config.DefaultAddr, dbOpts: db, Retention: agent.Retention, PruneInterval: config.DefaultPruneInterval}, serve),
		jcli.NewCommand(command{Name: "version", Group: other, Summary: "Print the j-mon version."}, struct{}{},
			func(_ context.Context, c *jcli.Call, _ *struct{}) error {
				_, err := fmt.Fprintf(c.Stdout, "j-mon %s\n", Version)
				return err
			}),
	)
	if err != nil {
		return nil, err
	}
	return &jcli.App[*jcli.Call]{Table: table, Intro: intro, Outro: outro()}, nil
}
