# VPSM resources (host metrics)

The resource-monitoring half of VPSM: CPU, memory, disk, network and a
per-process view, sampled on each VPS by `../mini-bot/` and pulled, stored
and displayed by `collector/`.

- **`collector/`** — the Go side that pulls reports from every mini-bot
  instance (or receives them over HTTP), and is the place usage data gets
  stored/queried. See `collector/CLAUDE.md`.
- **`e2e/`** — a local end-to-end harness: docker compose brings the
  collector up as one container and the things reporting to it as others, so
  the two halves are exercised across a real HTTP boundary. See
  `e2e/README.md`.
- **`AGENT-CONTRACT.md`** — the working document the protocol was settled
  in.

## Status

The collector is built out: ingest endpoint, SQLite storage, and terminal
views (`status`, `watch`, `host`). See `collector/CLAUDE.md`.

The mini-bot agent samples: CPU (with steal and iowait split out), memory,
filesystem capacity and inodes, disk and network throughput, and a
per-process task-manager view. It reads `/proc` directly and depends only on
`libc` (for `statvfs`). `--once` prints a sample; `--bench` measures what the
agent costs the host it watches. See `../mini-bot/CLAUDE.md`.

The two halves talk by **pull over SSH** (see Transport below): the agent
spools, the collector runs `mini-bot export` on the host whenever it runs
and acks what it stored. `../mini-bot/deploy/` installs the agent as a systemd
service.

`e2e/` runs both halves in containers and asserts the protocol over real
HTTP (`e2e/check.sh`). **It is out of date**: its `curl` stand-in agent
still writes the pre-OpenTelemetry JSON to `POST /v1/reports`, so it fails
until it is rewritten to send OTLP.

`AGENT-CONTRACT.md` is the working document the protocol was settled in:
what the agent provides field by field and the decisions reached on each.
It predates the move from push to pull and the move to OpenTelemetry, which
changed the transport and the encoding but not what is carried.

## Wire protocol

**OpenTelemetry metrics.** The agent emits OTLP `ResourceMetrics` in
OTLP/JSON with names from the OpenTelemetry semantic conventions: the host
is one resource (`host.id`, `host.name`, `os.*`), and each top process is a
resource of its own carrying `host.id` and `process.*`. The collector
decodes OTLP into its own `Report`/`Sample` types and stores those; nothing
past `protocol.Decode` sees OTLP. The authoritative mapping is
`collector/internal/protocol/otlp.go` (every metric name is a constant
there) and `../mini-bot/src/wire.rs`; change both ends together. Both are
tested against `collector/internal/protocol/testdata/mini-bot-sample.json`,
which mini-bot's tests write.

Where semconv has no name, the hostmetrics receiver's is used
(`system.filesystem.inodes.usage`, `system.processes.count` for the
run-queue figures, `system.linux.cpu.load_*`), and failing that one under
`vpsm.` (`vpsm.system.thread.count`, `vpsm.process.disk.io.rate`,
`vpsm.process.state`). Semconv's `cpu.mode` has no softirq, so it travels as
`softirq`; its `process.state` has no uninterruptible sleep, so that travels
as `blocked`.

`AGENT-CONTRACT.md` has the reasoning behind what is carried.

- **Transport: pull over SSH.** The collector is not always running —
  typically a laptop, behind NAT, which a VPS cannot reach but which can
  always reach the VPS. So the agent spools every sample to disk and the
  collector runs `ssh <host> mini-bot export`, which streams one JSON
  `PullFrame` per line (`protocol/pull.go`), each wrapping an OTLP
  request. The collector writes
  `ack <cursor>` back on stdin once a frame is *committed*, and only then
  does the agent delete it. SSH is the auth; the agent has no network code
  and its unit denies it sockets entirely. `export --follow` keeps the
  session open for a live view instead of a handshake per refresh.
- **Acks use a spool sequence number, not a timestamp**, so a clock stepped
  backwards cannot make an ack cover samples never delivered.
- **The spool is a backlog, not a history**: with regular pulls it holds
  minutes. Past half its cap (`VPSM_SPOOL_MAX_MB`) the oldest samples are
  thinned to one per `VPSM_SPOOL_THIN_SECS` — lossless for averages, since
  the wire carries counters — and only past the full cap are they dropped.
- **HTTP push is an OTLP/HTTP receiver** (`serve`, `POST /v1/metrics`,
  OTLP/JSON or protobuf, bearer token, optional gzip), so any OpenTelemetry
  exporter can feed a collector that runs all the time. The agent does not
  push.
- **Payload**: a sample is every data point sharing one host and one
  timestamp; a host takes 1..1024 per request. Every spooled sample carries
  the host's resource attributes, since OTLP has no per-batch header.
  Spooled samples carry no process list; the newest reading carries it, on
  export, because the collector keeps only the newest snapshot anyway.
- **OTLP/JSON is large**: about 8.5 KB a sample with one filesystem and one
  interface, ~50 KB on a host with twenty docker interfaces, against
  1.5–2 KB before. That shortens how long the spool's cap lasts without a
  pull; compressing the spool would win most of it back.
- **Invalid samples are discarded, not held.** A pulled sample that fails
  validation is dropped individually and acked past, the pull equivalent of
  a 4xx the agent must not retry; holding it would block everything behind.
- **Idempotency**: `(host id, sample timestamp)` identifies a sample.
  Re-delivery is counted as a duplicate and dropped, not an error, so an
  agent can retry a flush it is unsure landed. The HTTP response is OTLP's
  `ExportMetricsServiceResponse`, with `partialSuccess` when resources
  could not be filed.
- **Errors carry a stable code**: every non-2xx body is
  `{"error": "...", "code": "..."}` (HTTP ingest). The prose is for logs
  and its wording is not stable; `protocol.ErrorCode` is what to branch on.

### Counters, not rates

Where the kernel exposes a cumulative counter, the agent forwards the
counter and **the collector derives the rate** by diffing consecutive
samples — CPU time in seconds for all eight `/proc/stat` states, network
bytes, packets, errors and drops. On the wire they are cumulative OTLP
`Sum`s whose start time is the host's boot (`btime`). The collector is the only end that can see
across a gap in delivery: if a report is lost, diffing counters costs one
interval of resolution, where pre-computed rates would leave a hole nothing
can reason about.

The exception is anything whose identity does not survive between samples.
**Per-process figures are rates the agent computes**, because PIDs are
reused and short-lived processes appear and vanish inside one interval.
They travel as gauges whose start time marks the window they cover.

`system.uptime` is load-bearing: a drop between samples means the host
rebooted and every counter restarted, so the collector suppresses the
derived figures across that boundary rather than reporting a spike.

### Things that are easy to get wrong

These are documented in the protocol types because each one has a wrong
answer that looks plausible:

- **Memory `used_bytes` is `total - MemAvailable`**, never `total -
  MemFree`. Linux spends idle memory on page cache; by the naive definition
  a healthy box reads as ~100% full. Nothing downstream should recompute it.
- **Filesystem fullness is `used / (used + available)`**, the way `df` does
  it, which excludes the blocks reserved for root. This is why
  `available_bytes` is carried and is not redundant.
- **Inode usage is carried** — a filesystem with free bytes and no free
  inodes fails writes, and nothing in the byte figures hints at why.
- **`steal` is carried and graded on its own scale** (warn 5%, crit 15%).
  It is time the hypervisor gave to another guest, and often the only
  evidence that a VPS is oversold.
- **Process CPU is a share of one core in the collector and may exceed
  100.** On the wire it is semconv's `process.cpu.utilization`, a share of
  every core (0..1); the agent divides by the core count and the decoder
  multiplies back. Validating the collector's figure against 100 rejects
  real data.
- **Run-queue and blocked counts are host gauges on every sample**, not
  part of the snapshot-only process block. Paired with CPU `iowait` they
  separate "stuck on storage" from "busy", and that only reads as an answer
  over time.
- **`null` is not zero.** A process's I/O is absent when ptrace denied the
  read (no `vpsm.process.disk.io.rate` metric), and its user is absent when
  the uid did not resolve (no `process.owner` attribute). Both stay null
  through the decoder, the database, and the display.

### Not on the wire yet

Per-CPU breakdowns, per-block-device disk I/O, and `cached`/`buffers`
memory. All are sampled by the agent and have nowhere to go on the wire
yet; adding any of them is an additive change.
