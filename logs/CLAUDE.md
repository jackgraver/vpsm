# VPSM logs

The log half of VPSM: reading the logs services on a VPS produce, and
finding what matters in them.

## Status

`viewer/` is a Go program, `vpsm-logs`, that reads log files or stdin and
shows them in a Bubble Tea TUI with live search. On the VPS,
`mini-bot logs` reads the journal and emits one JSON line per entry, and
the viewer runs it over SSH itself:

```
vpsm-logs -ssh st-vps                              last hour, then live
vpsm-logs -ssh st-vps -since -6h -source backend -level warn
vpsm-logs -ssh st-vps -print -q timeout            grep-style, no follow
```

**Use `-ssh` rather than piping from ssh.** In `ssh host mini-bot logs |
vpsm-logs` both programs read the terminal: ssh forwards keystrokes to the
remote command, and each key goes to whichever reads first, so keys meant
for the viewer vanish. `-ssh` runs ssh with stdin on /dev/null, holds its
stderr until the viewer exits (so an auth error does not scribble over
the screen), and kills it on quit rather than leaving it until the next
line arrives. `ssh -n` makes the pipe form work if you need it.

Not built yet: `vpsm-logs pull <host>` keeping a local cache and the last
cursor, so repeated pulls fetch only what is new (see Next).

## On the VPS: journald is the log store

Decided: logs stay where the host already keeps them, in journald, and
mini-bot reads them in place. The metrics spool is a backlog that is
deleted once collected; logs are a history you search later and are far
larger, so copying them into a mini-bot spool would store everything twice
and compete with the workload for disk I/O.

- **Docker uses the journald log driver** (`mini-bot/deploy/docker-daemon.json`,
  `tag` set to the container name, and the compose project and service
  labels copied into each entry, so `src` is `backend` rather than
  `simple-track-backend-1`; containers created before that setting keep
  their full name). Everything on the target VPS except
  Caddy is Docker; Caddy is a systemd unit and logs to the journal
  natively. `docker logs` keeps working with this driver.
- **journald is capped at 2G and 30 days, persistent, with no rate limit**
  (`mini-bot/deploy/journald-vpsm.conf`). The VPS has 25 GB.
- **The pull user is in `systemd-journal`**, which grants reading the
  journal and nothing else. Reading Docker's json-file logs directly would
  have needed root or the `docker` group, which is root in all but name.
- `install.sh` sets up the group and journald. It does not switch Docker's
  driver: that restarts every container, so it prints the steps instead.

Why journald over reading Docker's json files: a resumable cursor
(`--after-cursor`) instead of tracking inode + offset across rotations; one
disk cap for the host; time and per-service filtering done on the VPS; and
non-Docker services covered by the same path.

## Line format (`mini-bot logs` → viewer)

One JSON object per line. Written by `../mini-bot/src/logs.rs`, read by
`viewer/internal/logline` (`unwrapJournal`); change both together.

```
{"cursor":"s=…","t":1763287200123456,"src":"web","stream":"stderr","pri":3,"msg":"…"}
```

| field | meaning |
|---|---|
| `cursor` | journald's, opaque. Pass it back as `--after-cursor` to resume. |
| `t` | microseconds since the epoch, when journald received it |
| `src` | compose service, else container name, else systemd service without `.service`, else syslog identifier, else command |
| `stream` | `stdout`/`stderr`, containers only |
| `pri` | syslog priority 0–7, **only when the program chose it** |
| `sys` | `true` on the operating system's own lines, absent otherwise |
| `msg` | the message; Docker's 16 KiB partial lines rejoined |

`pri` is left out for output journald captured from a stream, because that
priority is set by stream, not content: Docker marks every stderr line 3
("error"), and a unit's stdout gets 6 regardless. Many apps log routine
output to stderr. So the viewer takes the level from the text, and uses
`pri` only when the text gives none.

In the viewer, each `src` becomes its own source (label, header count,
`-print` prefix), and continuation lines only continue their own
service's entries, since a pulled journal interleaves services.

## Using the viewer

```
vpsm-logs [-q search] [-level warn] [-print] [path ...]
```

- Paths are files (plain or gzip, detected by content), or directories,
  whose regular files are read with rotations oldest first
  (`app.log.2.gz`, `app.log.1`, `app.log`). `-` or no path reads stdin, in
  which case keys are read from `/dev/tty`.
- Several sources are interleaved into one timeline by timestamp.
- When stdout is not a terminal (or with `-print`) the matching lines are
  printed instead, so the same flags work in a pipeline.
- Flags may come before or after paths. Everything after `--` is a path, for
  names that start with a dash.
- Exit status: 0 success, 1 failure, 2 a bad flag.

Keys: `/` search (live, as you type), `l`/`L` step the minimum level, `s`
show/hide system lines, `h` show/hide health checks, `esc` removes the search and then the level,
`enter` shows one line in full (JSON pretty-printed), `g`/`G` top/bottom,
`q` quit.

**JSON lines are shown as a summary**, not raw: `2026-11-30T10:00:00.500Z
request event=http.request method=GET route=/media/:id status=404 …`. Time and
level come out of the object (the level is the badge); `msg` leads, then
`event`/`method`/`route`/`status`/`latency_ms`/user/`err`, then the other keys
in their original order; nested values stay compact JSON. `Entry.Text` keeps
the original, and a search matches either form (`status=404` or
`"status":404`). `enter` lays the line out as an aligned key table with
arrays one item per row (`db_repeated`, `db_calls`). `-print` writes the
summary with the level added (`time LEVEL msg k=v …`), which is the form to
use from an agent or a pipeline; `-raw` prints the original JSON instead.
Code: `internal/logline/fields.go`.

**Live.** Stdin alone is read as it arrives, never to the end first, since
`--follow` never ends. Lines are parsed and filtered as they come, only the
new ones; the view follows while the cursor is on the newest line and
stays put once you scroll up. The header says `● live`, then `ended`.

## Layout

`viewer/` follows the collector's shape: `main.go` is a doc comment and
`startup.Run()`; nothing else goes there.

- `internal/startup` — `app.go` declares the flags for
  [j-cli](https://github.com/jackgraver/j-cli); `startup.go` decides
  stdin-vs-files and viewer-vs-print.
- `internal/load` — opening, gunzipping, directory expansion, line reading,
  interleaving several sources.
- `internal/logline` — per-line level and timestamp detection. Stateful per
  source (Docker partial lines, continuation lines), so one `Parser` per
  source.
- `internal/filter` — the search and level filter, and match spans for
  highlighting.
- `internal/tui` — the viewer. Tests drive it through `Update` with key
  messages and read `View()`, as in j-cicd.

## Decisions worth not re-litigating

- **No declared format.** Logs are whatever the services print, so every
  line is kept as text and parsing only *adds* a level and a time when it
  can recognise them. A wrong guess costs a mis-coloured line; a line
  nobody recognised still shows up and is still searchable. Recognised:
  Docker's json-file wrapper, JSON (zap, zerolog, pino numeric levels, slog,
  logrus, ECS, journald `-o json`), logfmt, plain-text level words and
  ISO/syslog/CLF timestamps, and HTTP access logs by status (5xx error, 4xx
  warn).
- **Docker's json-file format is unwrapped** too, for logs copied off a
  host that still uses the default driver. Its 16 KiB partial lines are
  rejoined, and its timestamp is put in front of the text as `docker logs
  -t` does — as is journald's for pulled lines.
- **Plain-text level words must be uppercase or bracketed, and near the
  start** (first 120 bytes). "retrying after error" is message text, not
  the line's level; "ERROR" or "[error]" at the front is.
- **Continuation lines inherit level and time** from the entry above, so a
  level filter keeps a stack trace with its error. In a log whose lines
  carry timestamps, any line without one is a continuation; otherwise only
  indented lines and stack-frame shapes are. This is judged on the
  application's text, before Docker's own stamp, which every line has.
- **A level filter hides lines with no level.** "Warnings and up" should not
  be padded with unclassified noise; `esc` brings them back.
- **Search is a smart-case substring**, as in ripgrep and vim: lowercase
  ignores case, any uppercase makes it exact. Not a regex, on purpose, for
  v1. **It also matches the source name**, so `backend` finds everything the
  backend logged, which rarely says "backend" in its own text.
- **The operating system's lines are hidden by default** (`s`, or
  `-system`). Measured on st-vps over an hour: 3,660 lines, of which 127
  were the apps (frontend, backend, Caddy). The rest was systemd (each SSH
  login starts a user session, ~25 lines), firewall blocks from the
  kernel, sshd/logind, the Docker daemon and containerd. mini-bot marks
  them `sys`, since only the journal knows a line's transport and unit:
  the kernel, login sessions and the per-user systemd, and a fixed list
  of OS programs (`SYSTEM_PROGRAMS` in `mini-bot/src/logs.rs`, plus any
  `systemd-*`). Everything else — containers, Caddy, anything installed
  later — is the host's own and shown without configuring anything.
- **Health checks are hidden by default** (`h`, or `-health`). A container
  probed every 10s buries its real traffic. A probe is a request to
  `/health`, `/healthz`, `/ready`, `/livez`, `/ping` and similar, or a GET
  from loopback: inside a container real traffic arrives from the bridge
  through the reverse proxy, so loopback is the HEALTHCHECK. The header
  counts what is hidden.
- **Gin request lines** (`[GIN] 2026/11/16 - 21:12:45 | 401 | ...`) are
  graded by status like access logs and their timestamp is read. Without
  that, a Gin line following a timestamped slog line was taken for its
  continuation and inherited its level.
- **Everything is loaded into memory.** Fine for the logs one VPS keeps;
  lines over 1 MiB are cut, not dropped.

## Next

- `vpsm-logs pull <host>`: run `ssh host mini-bot logs --after-cursor C`,
  append to `~/.local/share/vpsm/logs/<host>/YYYY-MM-DD.jsonl.gz`, store the
  last cursor; first pull uses `--since`. `vpsm-logs host <host>` opens the
  cache. The cache files are the line format above, so the viewer already
  reads them.
- Remote search for what is older than the cache (`journalctl --grep` via
  `mini-bot logs`), live follow in the TUI, regex search.
