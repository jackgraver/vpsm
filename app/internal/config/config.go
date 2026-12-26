// Package config holds the collector's defaults and the settings for serving.
// Flags and environment variables are declared in internal/startup.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Defaults for every setting.
const (
	DefaultAddr          = "127.0.0.1:8777"
	DefaultRetention     = 14 * 24 * time.Hour
	DefaultPruneInterval = time.Hour
	DefaultHistory       = 30
)

// DefaultDBPath is where the database lives when neither -db nor J_MON_DB
// says otherwise: $XDG_DATA_HOME/j-mon/j-mon.db, or ~/.local/share/j-mon/j-mon.db.
//
// It is deliberately not relative to the working directory. A pull acks
// what it stores, and the agent then deletes it, so a pull that quietly
// wrote to a stray ./j-mon.db in whatever directory the command ran from
// would lose that history from the real database for good.
func DefaultDBPath() string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" && filepath.IsAbs(d) {
		return filepath.Join(d, "j-mon", "j-mon.db")
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".local", "share", "j-mon", "j-mon.db")
	}
	return "j-mon.db" // no home directory at all: nothing better to offer
}

// Config is everything `serve` needs to run.
type Config struct {
	// Addr is the listen address for `serve`. It defaults to loopback: a
	// collector should be deliberately exposed (behind a reverse proxy with
	// TLS, or on a private network), not by accident.
	Addr string

	// DBPath is the SQLite file. Agents' reports land here and the CLI reads
	// from here.
	DBPath string

	// Token is the shared bearer token agents and readers authenticate with.
	Token string

	// AllowAnonymous serves without authentication. Required to be explicit
	// because the alternative — silently accepting unauthenticated reports —
	// means anyone who can reach the port can forge or flood your metrics.
	AllowAnonymous bool

	// Retention is how long samples are kept; zero keeps them forever.
	Retention time.Duration

	// PruneInterval is how often expired samples are swept.
	PruneInterval time.Duration
}

// Validate checks the config is coherent for serving.
func (c *Config) Validate() error {
	if c.Addr == "" {
		return fmt.Errorf("listen address is empty")
	}
	if c.DBPath == "" {
		return fmt.Errorf("database path is empty")
	}
	if c.Token == "" && !c.AllowAnonymous {
		return fmt.Errorf("no auth token set: pass -token, set J_MON_TOKEN, " +
			"or pass -allow-anonymous to serve without authentication")
	}
	if c.Token != "" && c.AllowAnonymous {
		return fmt.Errorf("-allow-anonymous conflicts with a configured token")
	}
	if c.Retention < 0 {
		return fmt.Errorf("retention is negative")
	}
	if c.PruneInterval <= 0 {
		return fmt.Errorf("prune interval must be positive")
	}
	return nil
}

// SplitTargets parses a comma- or space-separated list of pull targets.
func SplitTargets(raw string) []string {
	return strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' })
}
