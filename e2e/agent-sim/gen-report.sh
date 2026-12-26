#!/bin/sh
#
# Emit one OTLP metrics request (OTLP/JSON) on stdout.
#
# A stand-in sender for the collector's HTTP receiver, since j-mon-agent only
# hands its samples over by pull (see ../README.md). It uses the same metric
# names and attributes as j-mon-agent, plus fixed numbers check.sh can assert on.
#
# Hand-written so the bytes are readable. The cost is that it can drift from
# otlp.go silently, because a receiver ignores metrics it does not know.
# ../check.sh is what catches that: it asserts on *rendered values*, so a
# metric that stops arriving shows up as a dash.
#
# Usage:
#   gen-report.sh <host-id> [samples] [tick] [end-epoch]
#
#   host-id     J_MON_HOST_ID equivalent. Required; the collector 400s without it.
#   samples     How many samples the report carries (default 1, max 1024).
#   tick        Counter ordinal for the oldest sample. Advance it between
#               calls so cumulative counters move forward and the collector
#               has something to diff.
#   end-epoch   Timestamp of the NEWEST sample, as unix seconds (default now).
#
# Environment:
#   INTERVAL_SECS  Spacing between samples in a batch (default 5).
#   PROFILE        healthy (default) or hot. See below.
#
# PROFILE=hot produces a host in trouble on the axes the collector grades
# separately: 25% steal, a filesystem at 97% bytes and 99% inodes, swap in
# use, and network error counters that are moving. It is the case the fleet
# overview's flags column exists for, so it is worth being able to produce on
# demand.

set -eu

host_id=${1:?usage: gen-report.sh <host-id> [samples] [tick] [end-epoch]}
samples=${2:-1}
tick=${3:-1}
end_epoch=${4:-$(date -u +%s)}

interval=${INTERVAL_SECS:-5}
profile=${PROFILE:-healthy}

# A 4-core box at 100 Hz accrues 400 ticks of CPU time per wall second, so one
# interval is 400 * interval ticks spread across the eight states. Keeping the
# per-sample deltas summing to exactly that is what makes the collector's
# derived percentages come out as intended rather than as arbitrary noise.
cores=4
ticks_per_sample=$(( cores * 100 * interval ))

case "$profile" in
healthy)
    d_steal=$(( ticks_per_sample / 200 ))     # 0.5%
    swap_used=0
    fs_used=21474836480                       # 20 GiB of 50
    fs_avail=29527900160
    fs_inodes_used=412000
    net_err_growth=0
    blocked=1
    load1=0.42 load5=0.55 load15=0.61
    ;;
hot)
    d_steal=$(( ticks_per_sample / 4 ))       # 25% — past the 15% crit line
    swap_used=1610612736
    fs_used=50465865728                       # 96.9% by df's reckoning
    fs_avail=1610612736
    fs_inodes_used=3250000                    # 99.2% of inodes
    net_err_growth=9
    blocked=11
    load1=7.21 load5=6.04 load15=4.88
    ;;
*)
    echo "gen-report.sh: unknown PROFILE=$profile (want healthy or hot)" >&2
    exit 2
    ;;
esac

# Whatever steal takes, idle gives up, so the eight deltas still total
# ticks_per_sample and the host does not appear to gain or lose a CPU.
d_user=$(( ticks_per_sample * 15 / 100 ))
d_nice=0
d_system=$(( ticks_per_sample * 5 / 100 ))
d_iowait=$(( ticks_per_sample * 3 / 100 ))
d_irq=$(( ticks_per_sample / 200 ))
d_softirq=$(( ticks_per_sample / 100 ))
d_idle=$(( ticks_per_sample - d_user - d_nice - d_system - d_iowait - d_irq - d_softirq - d_steal ))

mem_total=8589934592
mem_avail=3221225472
# total - MemAvailable, never total - MemFree, which would make a healthy box
# read as ~100% full.
mem_used=$(( mem_total - mem_avail ))

# --- OTLP building blocks --------------------------------------------------

# str|int <key> <value> — one attribute.
str() { printf '{"key":"%s","value":{"stringValue":"%s"}}' "$1" "$2"; }
int() { printf '{"key":"%s","value":{"intValue":"%s"}}' "$1" "$2"; }

# Commas between siblings: `first=1` opens a list, `comma` separates it.
comma() { [ "$first" = 1 ] || printf ','; first=0; }

# metric <name> <unit> <counter|updown|gauge> — opens a metric; `end` closes it.
metric() {
    [ "$first_metric" = 1 ] || printf ','
    first_metric=0
    printf '{"name":"%s","unit":"%s",' "$1" "$2"
    case "$3" in
    counter) printf '"sum":{"aggregationTemporality":2,"isMonotonic":true,"dataPoints":[' ;;
    updown) printf '"sum":{"aggregationTemporality":2,"isMonotonic":false,"dataPoints":[' ;;
    gauge) printf '"gauge":{"dataPoints":[' ;;
    esac
    first=1
}
end() { printf ']}}'; }

# point <asInt|asDouble> <value> [attribute...]
#
# 64-bit integers are strings in OTLP/JSON, doubles are plain numbers.
point() {
    kind=$1 value=$2
    shift 2
    comma
    printf '{"startTimeUnixNano":"%s000000000","timeUnixNano":"%s000000000",' "$start" "$at"
    [ "$kind" = asInt ] && value="\"$value\""
    printf '"%s":%s' "$kind" "$value"
    if [ $# -gt 0 ]; then
        printf ',"attributes":[%s' "$1"
        shift
        for attribute; do printf ',%s' "$attribute"; done
        printf ']'
    fi
    printf '}'
}

one() { metric "$1" "$2" "$3"; point "$4" "$5"; end; }

# cpu <mode> <ticks> — seconds on the wire, from 100 Hz ticks.
cpu() { point asDouble "$(printf '%d.%02d' $(( $2 / 100 )) $(( $2 % 100 )))" "$(str cpu.mode "$1")"; }

# fs <device> <mount> <state> <value>
fs() {
    point asInt "$4" "$(str system.device.name "$1")" "$(str system.filesystem.mountpoint "$2")" \
        "$(str system.filesystem.type ext4)" "$(str system.filesystem.state "$3")"
}

# net <metric> <unit> <interface attribute> <received> <transmitted>
net() {
    metric "$1" "$2" counter
    point asInt "$4" "$(str "$3" eth0)" "$(str network.io.direction receive)"
    point asInt "$5" "$(str "$3" eth0)" "$(str network.io.direction transmit)"
    end
}

host_attributes() {
    str host.id "$host_id"; printf ','
    str host.name "${SIM_HOSTNAME:-$host_id}"; printf ','
    str os.type linux; printf ','
    str os.description 'Alpine Linux 3.22'; printf ','
    str os.version 6.18.63
}

open_metrics() {
    printf ']},"scopeMetrics":[{"scope":{"name":"j-mon-agent","version":"agent-sim"},"metrics":['
    first_metric=1
}

# process <pid> <ppid> <name> <command> <state> <uid> <user> <threads>
#         <cpu utilization> <rss> <virtual> <read/s> <write/s>
#
# "-" for the user or the rates leaves them out, which is how a sender says
# "not measured". That is not the same as zero, and the collector must not
# show it as zero.
process() {
    printf ',{"resource":{"attributes":['
    host_attributes
    printf ',%s,%s' "$(int process.pid "$1")" "$(int process.parent_pid "$2")"
    printf ',%s,%s' "$(str process.executable.name "$3")" "$(str process.command_line "$4")"
    printf ',%s,%s' "$(str j_mon.process.state "$5")" "$(int process.user.id "$6")"
    [ "$7" = - ] || printf ',%s' "$(str process.owner "$7")"
    open_metrics
    one process.thread.count '{thread}' updown asInt "$8"
    shift 8
    one process.memory.usage By updown asInt "$2"
    one process.memory.virtual By updown asInt "$3"
    # Rates cover the last interval, so that is where they start.
    boot=$start start=$(( at - interval ))
    one process.cpu.utilization 1 gauge asDouble "$1"
    if [ "$4" != - ]; then
        metric j_mon.process.disk.io.rate By/s gauge
        point asDouble "$4" "$(str disk.io.direction read)"
        point asDouble "$5" "$(str disk.io.direction write)"
        end
    fi
    start=$boot
    printf ']}]}'
}

# --- the request -----------------------------------------------------------

printf '{"resourceMetrics":['

i=0
while [ "$i" -lt "$samples" ]; do
    # i counts from the oldest sample, so counters advance with it and the
    # newest sample is the one stamped end_epoch.
    n=$(( tick + i ))
    at=$(( end_epoch - interval * (samples - 1 - i) ))
    uptime=$(( 100000 + n * interval ))
    start=$(( at - uptime ))

    [ "$i" -gt 0 ] && printf ','
    printf '{"resource":{"attributes":['
    host_attributes
    open_metrics

    metric system.cpu.time s counter
    cpu user $(( 400000 + n * d_user ))
    cpu nice $(( 1000 + n * d_nice ))
    cpu system $(( 90000 + n * d_system ))
    cpu idle $(( 3000000 + n * d_idle ))
    cpu iowait $(( 20000 + n * d_iowait ))
    cpu interrupt $(( 5000 + n * d_irq ))
    cpu softirq $(( 8000 + n * d_softirq ))
    cpu steal $(( 1500 + n * d_steal ))
    end
    one system.cpu.logical.count '{cpu}' updown asInt "$cores"
    one system.linux.cpu.load_1m '{thread}' gauge asDouble "$load1"
    one system.linux.cpu.load_5m '{thread}' gauge asDouble "$load5"
    one system.linux.cpu.load_15m '{thread}' gauge asDouble "$load15"
    one system.uptime s gauge asDouble "$uptime"

    # Paired with CPU iowait these separate "stuck on storage" from "busy",
    # and that only reads as an answer with history, so every sample has them.
    metric system.processes.count '{process}' updown
    point asInt 3 "$(str status running)"
    point asInt "$blocked" "$(str status blocked)"
    end

    one system.memory.limit By updown asInt "$mem_total"
    metric system.memory.usage By updown
    point asInt "$mem_used" "$(str system.memory.state used)"
    point asInt "$mem_avail" "$(str system.memory.state available)"
    end
    metric system.paging.usage By updown
    point asInt "$swap_used" "$(str system.paging.state used)"
    point asInt $(( 2147483648 - swap_used )) "$(str system.paging.state free)"
    end

    # Two mounts, so the "fullest filesystem" column has something to pick
    # between. "reserved" is root's share: part of the total, but not of
    # df-style fullness, which is used/(used+free).
    metric system.filesystem.usage By updown
    fs /dev/vda1 / used "$fs_used"
    fs /dev/vda1 / free "$fs_avail"
    fs /dev/vda1 / reserved $(( 53687091200 - fs_used - fs_avail ))
    fs /dev/vdb1 /var/lib/docker used 32212254720
    fs /dev/vdb1 /var/lib/docker free 75161927680
    end
    metric system.filesystem.inodes.usage '{inode}' updown
    fs /dev/vda1 / used "$fs_inodes_used"
    fs /dev/vda1 / free $(( 3276800 - fs_inodes_used ))
    fs /dev/vdb1 /var/lib/docker used 198000
    fs /dev/vdb1 /var/lib/docker free 6355600
    end

    # Counters, not rates. For errors and drops the question is never the
    # rate, it is whether they are moving at all.
    net system.network.io By network.interface.name \
        $(( 900000000 + n * 1250000 )) $(( 400000000 + n * 300000 ))
    # Semconv names the interface differently on this one metric.
    net system.network.packet.count '{packet}' system.device.name \
        $(( 4200000 + n * 1100 )) $(( 3100000 + n * 900 ))
    net system.network.errors '{error}' network.interface.name $(( 7 + n * net_err_growth )) 0
    net system.network.packet.dropped '{packet}' network.interface.name $(( 3 + n * net_err_growth )) 0

    # Processes ride on the NEWEST sample only, as j-mon-agent does it: the
    # collector keeps one snapshot per host and discards the rest.
    if [ "$i" -eq $(( samples - 1 )) ]; then
        metric system.process.count '{process}' updown
        point asInt 3 "$(str process.state running)"
        point asInt 279 "$(str process.state sleeping)"
        point asInt 1 "$(str process.state blocked)"
        point asInt 1 "$(str process.state defunct)"
        point asInt 0 "$(str process.state stopped)"
        end
        one j_mon.system.thread.count '{thread}' updown asInt 1104
        printf ']}]}'

        # Utilization is a share of every core, so 1.95125 on four cores is
        # the 780.5% of one core the collector should show. Validating either
        # figure against 100% would reject real data.
        process 1234 1 postgres 'postgres: parallel worker' R 70 postgres 8 \
            1.95125 545259520 2147483648 1048576 262144
        # I/O not measured: ptrace denied the read.
        process 2048 1 nginx 'nginx: worker process' S 33 www-data 1 \
            0.03125 104857600 419430400 - -
        # The uid did not resolve to a name; the I/O really was zero.
        process 4096 1 mystery '/opt/vendor/bin/daemon --quiet' S 60813 - 2 \
            0.00075 2147483648 4294967296 0 0
        # A kernel thread: bracketed command, no I/O counters.
        process 57 2 kworker/3:1 '[kworker/3:1]' I 0 root 1 \
            0.00025 0 0 - -
    else
        printf ']}]}'
    fi
    i=$(( i + 1 ))
done

printf ']}\n'
