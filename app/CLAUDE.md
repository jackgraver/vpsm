# app

`j-mon`, the program that runs on the laptop. Its collector pulls metrics
from every `j-mon-agent` over SSH (see `../agent/CLAUDE.md`), or receives
them over HTTP, stores them, and renders them in the terminal. `j-mon logs`
is the log viewer; `../docs/logs.md` covers it, and this file the rest.

The collector does not need to run all the time: agents spool until it next pulls.

## Commands

    j-mon pull user@host          # fetch each agent's backlog, ack it, exit
    j-mon pull -follow user@host  # stay connected, store as samples are taken
    j-mon status -pull user@host  # pull, then the "anything on fire?" view
    j-mon watch -pull user@host   # live view over a held-open session per host
    j-mon host web-01             # everything known about one host
    j-mon logs -ssh user@host     # a host's logs, live (see ../docs/logs.md)
    j-mon serve -token <tok>      # HTTP ingest, for a collector that is always up

`J_MON_PULL=user@host,other` makes `-pull` the default for the metrics
commands, so `status` alone fetches first. Targets are ssh destinations
(`~/.ssh/config` aliases work) or `local`. The ssh runs with
`BatchMode=yes`, so a key that needs a passphrase must be in an agent.

The metrics commands read the SQLite file directly by default, or a remote
collector over HTTP with `-remote <url> -token <tok>`. Both satisfy the same
`query.Source` interface, so the views cannot tell which they were handed —
`internal/api.TestClientMatchesStorage` is the contract test that keeps the
two readings identical.

Settings resolve flag, then environment (`J_MON_*`), then default. Exit status:
0 success, 1 failure, 2 a bad command line, 3 a bad environment variable, 130
or 143 when Ctrl-C or SIGTERM cut a command short. `serve`, `watch` and
`pull -follow` run until stopped, so for them that is 0.

## Layout

- `main.go` — fixed entry point: a doc comment describing the app, then
  `func main() { startup.Run() }`. Don't add logic here.
- `internal/startup` — `app.go` declares every command, flag and environment
  variable for [j-cli](https://github.com/jackgraver/j-cli), which parses
  them; `startup.go` runs the metrics and collecting commands.
- `internal/logs` — the `logs` command and its viewer; layout in
  `../docs/logs.md`. It shares nothing with the metrics packages yet.
- `internal/protocol` — the j-mon-agent↔collector contract: OTLP decoding
  and encoding with the semconv names (`otlp.go`), the pull frame, and the
  `Report`/`Sample` types everything downstream works on. Changing the
  mapping means changing the agent too. Start here.
- `internal/storage` — SQLite: schema, ingest, reads (where counters become
  rates), retention sweep.
- `internal/query` — the read-side types and the `Source` interface that
  both storage and the HTTP client implement.
- `internal/api` — HTTP handlers (the OTLP/HTTP receiver and the read
  API), auth, request limits.
- `internal/client` — reads a *remote* collector's API as a `query.Source`.
- `internal/pull` — runs `j-mon-agent export` over SSH, stores each frame,
  acks it. Validation is per sample: an invalid one is discarded and acked
  past rather than blocking the batch, and nothing is acked that is not yet
  committed.
- `internal/view` — terminal rendering. Pure functions from query data to
  text; colour and width are passed in, not discovered.
- `internal/cli` — the command implementations, including pull fan-out
  and the reconnecting follow sessions behind `watch -pull`.
- `internal/config` — defaults, and the checks on `serve`'s settings.

## Decisions worth not re-litigating

Most of these were settled against `../docs/agent-contract.md`, which carries the
longer reasoning.

- **SQLite**, via pure-Go `modernc.org/sqlite` (no CGO, so the binary still
  cross-compiles static with no C toolchain and nothing to install on the
  host). WAL mode is not optional: it is what lets a CLI reader work against
  the file while the server writes to it.
- **The schema is versioned** (`PRAGMA user_version`) and `Open` refuses a
  file written by a different version rather than failing later on a column
  that moved. There is no upgrade path yet, deliberately — while the
  protocol settles, telling the operator to start a fresh file beats
  silently reinterpreting old columns.
- **Timestamps are stored as epoch milliseconds** — compact,
  integer-sortable, no timezone ambiguity. All times handed back are UTC.
- **Counters are stored raw and rates derived on read.** This is the whole
  reason the protocol carries counters: if a report is lost, the next diff
  spans the gap instead of leaving a hole. CPU is stored as seconds
  (OTLP's `system.cpu.time`), and percentages are ratios of deltas.
- **Process data is a snapshot, not a series.** One row per host, replaced
  per report, never per sample — a busy host has 500+ processes and
  high-cardinality command strings, and the question it answers is almost
  always about right now. A backfilled report cannot overwrite a newer
  snapshot. Widening to full history later is a new table, not a reshape.
- **Pull is the default transport; push stays.** A laptop collector behind
  NAT cannot be reached by a VPS, but can always reach it, and SSH brings
  auth with it. `serve` remains for a collector that is always up.
- **A one-shot pull shows the view even if a host is unreachable.** Its
  rows grade stale, which is the finding. `pull`, and the display commands
  with `-pull`, also apply retention, since without `serve` nothing else
  sweeps.
- **Auth is required to serve.** No token and no `-allow-anonymous` is a
  startup error, because the alternative — quietly accepting unauthenticated
  reports — means anyone who can reach the port can forge or flood metrics.
- **`serve` binds loopback by default.** A collector should be exposed
  deliberately (reverse proxy with TLS, or a private network).
- **Agent timestamps are trusted, within a day.** Ordering by the agent's
  clock is what makes buffered backfill land correctly. Samples stamped
  more than 24h in the future are rejected; past ones never are.
- **Sparklines use a fixed 0-100 scale.** An auto-fitted scale would make an
  idle host's 2-3% jitter look identical to a saturated one's, which is
  backwards for a fleet overview.
- **Unknown is not zero.** A rate the collector cannot derive — a single
  sample, a reboot, a counter reset — renders as a dash, never `0 B/s`. A
  process's `io` is null when ptrace denied it, not zero. A stale host is
  graded unknown regardless of what its last numbers said, because a silent
  agent is a finding and not a healthy host.
- **Some signals are graded on their own scale.** Steal warns at 5% and
  crits at 15%, against 75/90 for ordinary utilisation, because a few
  percent of stolen CPU means something a few percent of user CPU does not.
  Filesystem pressure is the worse of bytes and inodes, since a disk out of
  inodes fails writes with bytes to spare.
- **The overview has a flags column** so a red dot always has a visible
  cause. Steal, inode exhaustion, swap and moving error counters are
  exactly the problems a percentage column hides.
- **The views are a TUI in waiting.** Rendering is already a pure function
  of the data; `cli.Watch` is a redraw loop around it. Moving to a TUI
  framework replaces that loop and keeps everything beneath it.

## Terminal output

`internal/view` lays out its own columns rather than using `text/tabwriter`,
because cells carry ANSI colour codes that occupy no visible space — widths
are measured with `visibleLen`, and padding goes *outside* a cell's style
wrapper so trailing whitespace can still be trimmed. Colour is suppressed
when stdout is not a terminal, and when `NO_COLOR` is set.

## Toolchain

Go 1.25, module `j-mon`. Four direct dependencies:
`modernc.org/sqlite`, `j-cli`, and the official OTLP protobuf types
(`go.opentelemetry.io/proto/otlp`) with the protobuf runtime they need. Only
the `metrics`, `common` and `resource` packages are imported: the
collector-service package would pull in gRPC, and `MetricsData` is the same
message on the wire. Everything else is stdlib, and worth keeping that
way. `go test ./...` covers storage, protocol validation, the API, the
client/storage contract, and the renderers.

`Dockerfile` builds the server as a container image — `CGO_ENABLED=0`, which
the pure-Go SQLite driver is what makes possible. `../e2e` uses it to run the
collector against OTLP senders on a container network, and `../e2e/check.sh`
asserts over real HTTP the things unit tests can only assert in process:
which code comes back on each rejection, that a retried flush counts as a
duplicate, and that a `null` is still a `null` after JSON, SQLite and the
renderer have each had a turn at it.
