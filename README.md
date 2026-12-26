# j-mon

Lightweight monitoring for a handful of servers: host metrics and logs, in the
terminal, over plain SSH.

- **[app/](app/)** — `j-mon`, which runs on your machine: pulls metrics into SQLite and shows them, and searches logs
- **[agent/](agent/)** — `j-mon-agent`, a tiny Rust agent for each server, with no network code of its own
- **[docs/](docs/)** — the wire protocol and log format

    j-mon status -pull user@host    # CPU, memory, disk at a glance
    j-mon watch -pull user@host     # the same, live
    j-mon logs -ssh user@host       # search a server's logs, live

Metrics use OpenTelemetry's format and names, so other OpenTelemetry tools can
read them and `j-mon serve` can receive them.

For more details, see [CLAUDE.md](CLAUDE.md).
