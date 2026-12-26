package config

import (
	"strings"
	"testing"
	"time"
)

func TestValidate(t *testing.T) {
	good := Config{Addr: "127.0.0.1:8777", DBPath: "j-mon.db", Token: "abc", PruneInterval: time.Hour}
	if err := good.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	cases := []struct {
		name string
		cfg  Config
		want string
	}{
		{
			// Serving open by default would let anyone who can reach the
			// port forge or flood metrics, so it must be asked for.
			"no token and no opt-in",
			Config{Addr: "a", DBPath: "b", PruneInterval: time.Hour},
			"no auth token set",
		},
		{
			"token with anonymous",
			Config{Addr: "a", DBPath: "b", Token: "x", AllowAnonymous: true, PruneInterval: time.Hour},
			"conflicts",
		},
		{"no addr", Config{DBPath: "b", Token: "x", PruneInterval: time.Hour}, "listen address"},
		{"no db", Config{Addr: "a", Token: "x", PruneInterval: time.Hour}, "database path"},
		{"negative retention", Config{Addr: "a", DBPath: "b", Token: "x", Retention: -1, PruneInterval: time.Hour}, "retention"},
		{"zero prune interval", Config{Addr: "a", DBPath: "b", Token: "x"}, "prune interval"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if err == nil {
				t.Fatalf("Validate accepted %s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %q, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestAnonymousIsAllowedWhenAskedFor(t *testing.T) {
	cfg := Config{Addr: "a", DBPath: "b", AllowAnonymous: true, PruneInterval: time.Hour}
	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}
}

func TestZeroRetentionIsAllowed(t *testing.T) {
	// Zero means "keep forever", not "keep nothing".
	cfg := Config{Addr: "a", DBPath: "b", Token: "x", Retention: 0, PruneInterval: time.Hour}
	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}
}

func TestDefaultDBPathIsNotRelativeToCwd(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", "/data")
	if got, want := DefaultDBPath(), "/data/j-mon/j-mon.db"; got != want {
		t.Errorf("DefaultDBPath = %q, want %q", got, want)
	}

	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("HOME", "/home/u")
	if got, want := DefaultDBPath(), "/home/u/.local/share/j-mon/j-mon.db"; got != want {
		t.Errorf("DefaultDBPath = %q, want %q", got, want)
	}
}
