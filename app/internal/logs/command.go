package logs

import (
	"context"
	"os"

	cli "github.com/jackgraver/j-cli"
)

const details = `Paths may be files (plain or gzip), or directories, whose files are read in
rotation order. Several sources are interleaved by timestamp. With no path,
or a path of "-", logs are read from stdin:

    j-mon logs /var/log/nginx
    j-mon logs -level warn app.log app.log.1.gz
    docker logs web 2>&1 | j-mon logs
    j-mon logs -print -level error -q timeout app.log
    j-mon logs -ssh st-vps                       last hour of a VPS, then live
    j-mon logs -ssh st-vps -since -6h -source backend

Stdin is read as it arrives, so a following pipe keeps the viewer live.
Prefer -ssh to piping from ssh: piped, ssh also reads the keyboard and
swallows keys meant for the viewer (or use ssh -n).`

type options struct {
	Query   string   `flag:"q" value:"text" help:"start with this search (smart-case substring)"`
	Level   string   `flag:"level" value:"level" help:"start with this minimum level: debug, info, warn, error"`
	Raw     bool     `flag:"raw" help:"with -print: print JSON lines as they are, not as \"time LEVEL msg key=value ...\""`
	Print   bool     `flag:"print" help:"print matching lines instead of opening the viewer (default when stdout is not a terminal)"`
	Health  bool     `flag:"health" help:"include health checks and local probes (hidden by default; h toggles them in the viewer)"`
	System  bool     `flag:"system" help:"include the operating system's own lines from a VPS journal: kernel, logins, systemd, sshd (hidden by default; s toggles them in the viewer)"`
	Host    string   `flag:"ssh" value:"host" help:"read the logs of this host, by running \"j-mon-agent logs\" on it over ssh"`
	Since   string   `flag:"since" value:"time" help:"with -ssh: how far back to start (anything journalctl --since takes)"`
	Follow  bool     `flag:"follow" help:"with -ssh: keep streaming new lines (in -print mode only when given)"`
	Sources []string `flag:"source" value:"name" help:"with -ssh: only this service, container or unit"`
}

// Command is `j-mon logs`. group is the help section it is listed under and
// version is shown in the viewer.
func Command(group, version string, stdin *os.File) *cli.Command[*cli.Call] {
	return cli.NewCommand(cli.Command[*cli.Call]{
		Name: "logs", Group: group,
		Summary: "Browse and search a VPS's logs, or log files of any format.", Details: details,
		Args: "[path ...]", MaxArgs: cli.Unlimited,
	}, options{Since: "-1h", Follow: true}, func(_ context.Context, c *cli.Call, o *options) error {
		return view(c, o, version, stdin)
	})
}
