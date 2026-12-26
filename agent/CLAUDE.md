# j-mon-agent

The j-mon agent, shared by both halves. Deployed onto each VPS being
watched; samples local system usage (CPU, memory, disk, network, and
per-process usage) on an interval into an on-disk spool, which the collector
pulls over SSH (see `../app/CLAUDE.md`), and reads the
host's journal for the log viewer on request (`j-mon-agent logs`, see
`../docs/logs.md`).

## Why Rust

Needs to be a small, dependency-light, low-overhead static binary that can
run continuously (e.g. under systemd or cron) without itself becoming a
resource problem on the box it's monitoring. Measured on a 24-CPU, 489-process host: 445 KB binary, 2.3 MiB RSS, 3.67 ms
of CPU per sample, zero when idle. See Self-measurement below — `--bench`
re-measures all of it on whatever box you run it on.

## Layout

- `src/main.rs` — fixed entry point: a doc comment describing the app, the
  module list (which has to live in the crate root), then
  `fn main() { startup::run(); }`. Don't add logic here.
- `src/startup.rs` — `startup::run()` is where real wiring happens: load
  config, prime the sampler, run the sample loop.
- `src/config.rs` — environment-variable configuration (`J_MON_*`), plus the
  `--once` flag. Every setting has a working default; bad values warn and
  fall back rather than being fatal.
- `src/procfs.rs` — shared `/proc` plumbing: buffer-reusing file reads and
  the `sysconf` values (page size, clock ticks) needed to convert kernel
  units.
- `src/metrics.rs` — `Sampler`, which holds the previous reading so each
  `Sample` can describe the window between two of them, and degrades
  per-source when something under `/proc` can't be read.
- `src/metrics/{cpu,memory,disk,net,process,host}.rs` — one `/proc` source
  each, independent of one another.
- `src/render.rs` — human-readable text for a `Sample`. A local debugging
  view only (`--once`); nothing should ever parse it.
- `src/wire.rs` — a `Sample` as OpenTelemetry metrics in OTLP/JSON, with
  semantic-convention names, hand-written (no serde). Also where values the
  collector would reject are made safe.
- `src/spool.rs` — the on-disk backlog: append, rotate, thin, drop, ack.
- `src/lz.rs` — LZ4 block compression for sealed spool segments.
- `src/export.rs` — `j-mon-agent export [--follow]`, the command the collector
  runs over SSH to drain the spool.
- `src/logs.rs` — `j-mon-agent logs [...]`: runs `journalctl -o export` and
  re-emits each entry as one compact JSON line for the log viewer. Export
  format rather than journalctl's JSON, so no JSON parser is needed.
- `deploy/` — systemd unit, `install.sh`, the journald drop-in, and the
  Docker `daemon.json` that routes container logs to journald.

## Sampling approach

`/proc` is read directly rather than via a crate like `sysinfo`. The files
are stable, documented kernel interfaces, parsing them is a few lines each,
and it keeps full control over which files get opened per interval — which is
the thing that actually determines this agent's overhead.

Two conventions hold across the metrics modules, and new ones should follow
them:

- **Parsing is separated from I/O.** Each module exposes a `parse(&str)` that
  is unit-tested against captured fixtures, plus a thin reader. Tests don't
  depend on what the host they run on happens to look like.
- **Counters become rates in one place.** Almost everything in `/proc` is a
  monotonic counter since boot, so a `Sampler` differences consecutive
  readings via `metrics::per_sec`. Subtraction is always saturating: counters
  really do go backwards (CPU hotplug, interfaces recreated, disks
  reattached) and a wrapped `u64` becomes an absurd spike downstream.

A consequence worth knowing: the first sample arrives one interval after
startup, not immediately.

## Per-process metrics

The task-manager view (`metrics/process.rs`) is the costliest part of a
sample, and is built around keeping that cost down:

- Each interval reads one small file per process to rank them, then reads
  command line, owner and I/O only for the processes that make the top of a
  ranking. Doing the full read for every process would roughly quadruple the
  agent's syscall load for rows nobody looks at.
- Reports are capped (`J_MON_TOP_PROCESSES`) and carry the *union* of the top
  by CPU and the top by memory. Sorting that union by memory still gives
  exactly the top-by-memory ranking, so the cap costs nothing in fidelity.
- Per-process disk I/O needs `PTRACE_MODE_READ` on the target. It degrades to
  "not measured" (`None`, which is deliberately distinct from zero) when the
  agent lacks the privileges — e.g. under `yama/ptrace_scope=1` as a normal
  user.

## Toolchain

Rust edition 2024, plain `cargo build` / `cargo run` / `cargo test`.
`cargo run -- --once` prints a single sample and exits, which is the quickest
way to check the agent against a real box. `cargo run --release -- --bench`
measures the agent cost on this host.

The only dependency is `libc`, for `statvfs(3)`: filesystem capacity is the
one metric with no `/proc` file behind it. Keep it that way — anything new
should clear the same bar.

## Self-measurement

`cargo run --release -- --bench` measures what the agent costs the box it is
running on, and prints the interval trade-off. It measures the real binary on
the real host rather than a separate harness, which is why it ships in the
agent (it costs ~20 KB of the binary).

It reports three things: per-source sample latency, so optimisation effort
goes where the time actually is; the agent's own CPU and resident memory,
read from `/proc/self/stat` through the same parser used for every other
process; and a projection of duty cycle against sample interval.

Two measurement distinctions the output depends on, worth not collapsing:

- **Wall time per sample is latency; CPU time per sample is cost.** Only the
  second competes with the workload, and the duty-cycle projection is built
  from it.
- **Idle is measured, not assumed.** The agent sleeps between samples with no
  timers and no background threads, so idle cost should be zero — which is
  exactly the sort of property that quietly stops being true.

### Baseline

On a 24-CPU, 489-process host (NixOS 6.18, 100 Hz, NVMe), release build:

| | |
|---|---|
| Release binary | 445 KB |
| Resident memory | 2.3 MiB, unchanged over 60 samples |
| Idle CPU | below the kernel's accounting granularity |
| CPU per sample | 3.67 ms |
| Duty cycle @ 5s | 0.073% of one CPU |

Per-source, mean of a full sample at 3.60 ms:

| Source | Mean | Note |
|---|---|---|
| process ranking | 3.02 ms | **84% of a sample** |
| process top-10 enrichment | +0.21 ms | |
| process disk I/O | +0.07 ms | effectively free |
| process top-50 instead of top-10 | +0.87 ms | |
| network | 98 µs | scales with interface count |
| disk I/O | 47 µs | |
| filesystems (`statvfs`) | 44 µs | |
| cpu | 32 µs | |
| memory | 11 µs | |
| load + uptime | 10 µs | |

### What the baseline implies

- **Process ranking is the floor and everything else is noise.** It is one
  `/proc/<pid>/stat` read per process and scales with process count, not with
  any setting. Optimising the other sources is not worth the code.
- **`J_MON_PROCESS_IO` is free — leave it on.** 0.07 ms, because I/O is only
  read for processes that make the top of a ranking.
- **`J_MON_TOP_PROCESSES` is cheap but not free.** Going from 10 to 50
  roughly quadruples the enrichment cost; it is still only 0.87 ms. Payload
  size is the better reason to keep it small.
- **Interval choice is not primarily about agent cost.** Even at 1s the agent
  is 0.37% of one CPU. The real constraint pulls the other way: per-process
  CPU comes from a 100 Hz tick counter, so a 1s window quantises it to whole
  percentage points and a 10s window to 0.1. Short intervals buy frequency,
  not accuracy. 5s–15s is the sensible range; 1s only if frequency genuinely
  matters more than per-process precision.

If the process ranking pass ever does need to get cheaper, the honest options
are sampling processes on a slower cycle than the host gauges, or filtering
by a threshold during the scan rather than after it. Neither is worth doing
at 3 ms.

## Status

Sampling, self-measurement, serialisation, the spool, `export` and `logs`
are built and covered by tests. The agent has no network code and should not grow
any: the collector pulls. The transport is described in
`../docs/metrics.md` and in `../app/internal/protocol/pull.go`, which is
authoritative.

## Modes

    j-mon-agent                     sample into the spool forever (the service)
    j-mon-agent --once              print one sample and exit
    j-mon-agent --bench             measure the agent's own cost and exit
    j-mon-agent export [--follow]   stream the spool to a collector on stdout
    j-mon-agent logs [...]          read the journal as JSON lines (../docs/logs.md)

Configuration is environment variables (`J_MON_*`, see `config.rs`). The
service reads them from `/etc/j-mon/agent.env`. **`J_MON_HOST_ID` is
required to monitor and the agent exits non-zero without it**: hostnames
are not unique across VPSes, and data filed under the wrong host is found
weeks later. `export` runs over a bare SSH session without that
environment; every spooled sample already carries the host's resource
attributes, and it finds the spool at the default path, or `--spool <dir>`.

## The spool

`spool.rs` has the full layout in its module doc. What is worth knowing
before changing it:

- **Acks name a sequence number, never a time.** Lines are
  `<seq>\t<at_ms>\t<json>`; seqs only increase, and resume past the
  `cursor` file after a restart even if every segment was deleted.
- **Nothing is deleted on read**, only on ack, and the collector acks only
  what it has committed. Re-sending is safe (duplicates).
- **The newest segment is never deleted by an ack** — the daemon may still
  be appending to it. Deletes and rewrites take a `flock`; appends do not.
- **Spooled samples carry no process list.** The collector keeps only the
  newest snapshot, so the full newest sample lives in `latest` and export
  attaches it.
- **Sealed segments are compressed** (`lz.rs`, a hand-written LZ4 block so
  `libc` stays the only dependency). OTLP/JSON is verbose, about 8.5 KB a
  sample with one filesystem and one interface and ~50 KB with twenty docker
  interfaces, but consecutive samples barely differ: measured at 20x, 24 KB
  down to 1.2 KB. The active segment stays plain text so a follower can tail
  it. The cap counts compressed bytes. `export` sends plain JSON; `ssh -C`
  compresses it in transit.
- **A segment can be replaced between listing and opening it.** `export`
  then lists again; moving on instead would let an ack cover samples that
  were never sent.
- **Thinning before dropping.** Past half the cap, the oldest sealed
  segments are rewritten to one sample per `J_MON_SPOOL_THIN_SECS`. The wire
  carries counters, so averages across a thinned window stay exact.
- **Sharing.** The service runs as root (per-process I/O needs it), `export`
  as the SSH user. `install.sh` puts both in group `j-mon` with a setgid
  directory, and both ends set umask 007.

## Wire format notes

The wire is OpenTelemetry: each sample is OTLP `ResourceMetrics` (the host,
plus one resource per top process on the newest sample), and export joins
them into an `ExportMetricsServiceRequest` in OTLP/JSON. The collector's
decoder is `../app/internal/protocol/otlp.go`; both ends
are tested against `../app/internal/protocol/testdata/agent-sample.json`,
which `J_MON_UPDATE_GOLDEN=1 cargo test` regenerates.

Names are the semantic conventions for system and process metrics
(`system.cpu.time`, `system.memory.usage`, `system.filesystem.usage`,
`system.network.io`, `process.cpu.utilization`, …). Where they have no name
the hostmetrics receiver's is used (`system.filesystem.inodes.usage`,
`system.processes.count`), and failing that one under `j_mon.`; each case is
commented in `wire.rs`. The rules this side enforces:

- **Counters, not rates.** CPU time (seconds, all eight modes) and interface
  bytes/packets/errors/drops are cumulative `Sum`s whose start time is
  `btime` from `/proc/stat`, fixed for the life of a boot. Per-process
  figures stay rates, as gauges whose start time is the sample window.
- **Process CPU is semconv's utilization**: a share of every core, 0..1.
  The agent measures a share of one core and divides by the CPU count.
- Run-queue and blocked counts, uptime and the CPU count on every sample.
- Timestamps from the local clock even if it looks unsynchronised.
- Anything the collector rejects is fixed in `wire.rs` rather than shipped:
  control characters in process names/commands, commands over 512 bytes,
  more than 64 top processes, non-finite floats. A rejected sample is
  discarded, so a bug here is silent data loss — keep the tests honest.

Not on the wire yet: per-CPU breakdowns, per-block-device disk I/O, and
`cached`/`buffers` memory. They stay in `Sample` for `--once`.

## Logs

`j-mon-agent logs` copies and stores nothing: journald is the log store, and
the laptop resumes with journald's cursor. It runs as the SSH user, who
needs only the `systemd-journal` group, and it runs `journalctl` as a
child, which is the one place the agent spawns a process. That and the
`HashMap` for rejoining Docker's partial lines cost about 57 KB of binary
(518 KB to 575 KB); the sampling service never touches this code.

## Deploying

Releases go through j-cicd (`.cicd.yaml` here, project `j-mon-agent`; read
`j-cicd guide` for how to deploy or roll back). A release tests, builds the static musl binary from the Dockerfile's `artifact` stage
(`docker build --target artifact --output type=local,dest=dist .`), and
sends it to `j-cicd-agent` on the VPS, which installs it at
`/opt/j-mon/bin/j-mon-agent` (written beside the old one and renamed over it),
restarts `j-mon-agent.service`, requires it to stay up on the same process for
15s, and otherwise puts the previous binary back and restarts again.
A rollback reverts the last release by hand. A plain
`cargo build --release` on the laptop would link glibc dynamically and run
on the VPS only while its newest required symbol is no newer than the
VPS's glibc, which is why the build goes through the musl stage.

The one-time host setup is `install.sh`, as root, from a directory holding
`j-mon-agent`, `install.sh`, `j-mon-agent.service` and `journald-j-mon.conf`:

    sudo ./install.sh <host-id> [pull-user] [deploy-user]

It is idempotent: it upgrades the binary and unit and keeps an existing
`/etc/j-mon/agent.env` and spool. The binary lives in `/opt/j-mon/bin`
(`/usr/local/bin/j-mon-agent` is a symlink to it, for `ssh <host> j-mon-agent`).
With a `deploy-user` (the login `j-cicd-agent` runs as), that directory
belongs to it and `/etc/sudoers.d/j-mon-agent` lets it run exactly
`systemctl restart j-mon-agent.service` as root, so deploys need no other
root access. That user can then choose what root runs here, so only give
it to one that could already become root (sudo or docker group). Re-running
without the argument keeps the existing deploy user. Changes to the unit
file or `journald-j-mon.conf` still go through `install.sh`; deploys ship
only the binary.

A host still running mini-bot, the agent's old name, is moved over with
`migrate-from-vpsm.sh` instead, from the same directory. Delete that script
once no such host is left.

The agent config entry on the VPS (`~/.config/j-cicd-agent.yaml`):

    - name: j-mon-agent
      files: [{name: j-mon-agent, path: /opt/j-mon/bin/j-mon-agent}]
      systemd: {unit: j-mon-agent.service, settle: 15s}

Note that an agent inside a container reads the *host's* `/proc/stat` and
`/proc/meminfo` but only its own PID namespace, so host gauges and the
process list describe different things. See `../e2e/README.md`.
