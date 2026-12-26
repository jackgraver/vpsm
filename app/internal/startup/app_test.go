package startup

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	jcli "github.com/jackgraver/j-cli"

	"j-mon/internal/config"
)

// testApp sees only env, not the environment the tests run in.
func testApp(t *testing.T, env map[string]string) (app *jcli.App[*jcli.Call], stdout, stderr *bytes.Buffer) {
	t.Helper()
	app, err := newApp(nil)
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr = &bytes.Buffer{}, &bytes.Buffer{}
	app.Stdout, app.Stderr = stdout, stderr
	app.LookupEnv = func(name string) (string, bool) { v, ok := env[name]; return v, ok }
	return app, stdout, stderr
}

func parse[O any](t *testing.T, env map[string]string, args ...string) *O {
	t.Helper()
	app, _, _ := testApp(t, env)
	_, _, opts, err := app.Parse(args)
	if err != nil {
		t.Fatalf("%q: %v", args, err)
	}
	return opts.(*O)
}

func TestCommandTableIsValid(t *testing.T) {
	app, _, _ := testApp(t, nil)
	if err := app.Check(); err != nil {
		t.Error(err)
	}
}

func TestDefaults(t *testing.T) {
	// An empty variable counts as unset.
	o := parse[serveOpts](t, map[string]string{"J_MON_ADDR": "", "J_MON_RETENTION": ""}, "serve")
	if o.Addr != config.DefaultAddr || o.DBPath != config.DefaultDBPath() || o.Token != "" ||
		time.Duration(o.Retention) != config.DefaultRetention || o.PruneInterval != config.DefaultPruneInterval {
		t.Errorf("serve defaults = %+v", o)
	}
	// Loopback by default: a collector should be exposed deliberately.
	if !strings.HasPrefix(o.Addr, "127.0.0.1:") {
		t.Errorf("default Addr = %q, want a loopback address", o.Addr)
	}
}

func TestFlagThenEnvironmentThenDefault(t *testing.T) {
	env := map[string]string{
		"J_MON_ADDR": "0.0.0.0:9000", "J_MON_DB": "/srv/j-mon.db", "J_MON_TOKEN": "abc",
		"J_MON_REMOTE": "https://j-mon.example.com", "J_MON_RETENTION": "48h", "J_MON_AGENT_CMD": "agent",
	}
	s := parse[serveOpts](t, env, "serve", "-addr", "127.0.0.1:1")
	if s.Addr != "127.0.0.1:1" || s.DBPath != "/srv/j-mon.db" || s.Token != "abc" || time.Duration(s.Retention) != 48*time.Hour {
		t.Errorf("serve = %+v", s)
	}
	d := parse[displayOpts](t, env, "host", "db-01", "-retention", "0", "-db", "x.db")
	if d.Remote != "https://j-mon.example.com" || d.AgentCommand != "agent" || d.DBPath != "x.db" || d.Retention != 0 {
		t.Errorf("host = %+v", d)
	}
}

func TestPullTargetsSplitAtCommasAndSpaces(t *testing.T) {
	want := []string{"a@x", "b", "c"}
	env := map[string]string{"J_MON_PULL": "a@x, b c"}
	if got := parse[displayOpts](t, env, "status").targets(); !reflect.DeepEqual(got, want) {
		t.Errorf("J_MON_PULL: %q", got)
	}
	if got := parse[watchOpts](t, nil, "watch", "-pull", "a@x b,c").targets(); !reflect.DeepEqual(got, want) {
		t.Errorf("-pull: %q", got)
	}
	if got := parse[displayOpts](t, env, "status", "-pull", "").targets(); len(got) != 0 {
		t.Errorf("-pull '' should turn J_MON_PULL off, got %q", got)
	}
}

func TestBadRetentionIsRefusedBeforeTouchingTheDatabase(t *testing.T) {
	db := filepath.Join(t.TempDir(), "j-mon.db")
	for _, cmd := range []string{"serve", "pull local", "status", "watch", "host a"} {
		for _, v := range []string{"nonsense", "-1h"} {
			args := append(strings.Fields(cmd), "-db", db)
			app, _, stderr := testApp(t, map[string]string{"J_MON_RETENTION": v})
			if code := app.Run(args); code != jcli.ExitConfig || !strings.Contains(stderr.String(), "$J_MON_RETENTION") {
				t.Errorf("%s, J_MON_RETENTION=%s: exit %d, %q", cmd, v, code, stderr)
			}
			app, _, stderr = testApp(t, nil)
			if code := app.Run(append(args, "-retention", v)); code != jcli.ExitUsage || !strings.Contains(stderr.String(), "--retention") {
				t.Errorf("%s -retention %s: exit %d, %q", cmd, v, code, stderr)
			}
		}
	}
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Errorf("the database was created: %v", err)
	}
}

func TestHelpDoesNotShowTheToken(t *testing.T) {
	for _, cmd := range []string{"serve", "status", "watch", "host"} {
		app, stdout, stderr := testApp(t, map[string]string{"J_MON_TOKEN": "hunter2"})
		if code := app.Run([]string{cmd, "-h"}); code != 0 || stderr.Len() > 0 || !strings.Contains(stdout.String(), "$J_MON_TOKEN") {
			t.Errorf("%s -h: exit %d, stdout %q, stderr %q", cmd, code, stdout, stderr)
		}
		if strings.Contains(stdout.String(), "hunter2") {
			t.Errorf("%s -h shows the token", cmd)
		}
	}
}

func TestVersionSpellings(t *testing.T) {
	for _, arg := range []string{"version", "-version", "--version"} {
		app, stdout, _ := testApp(t, nil)
		if code := app.Run([]string{arg}); code != 0 || stdout.String() != "j-mon "+Version+"\n" {
			t.Errorf("%s: exit %d, %q", arg, code, stdout)
		}
	}
}
