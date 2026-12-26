#!/bin/sh
#
# Install or upgrade j-mon-agent on this host. Run as root, from a directory
# holding the `j-mon-agent` binary, `j-mon-agent.service` and
# `journald-j-mon.conf`:
#
#   sudo ./install.sh <host-id> [pull-user] [deploy-user]
#
#   host-id      J_MON_HOST_ID: the name this host's data is filed under. Must
#                be unique across your hosts and must never change.
#   pull-user    The login the laptop SSHes in as to run `j-mon-agent export` and
#                `j-mon-agent logs`. Defaults to the user who ran sudo.
#   deploy-user  Optional: the login j-cicd-agent runs as, to let it upgrade
#                j-mon-agent without root (see "Deploys" below).
#
# Re-running is safe: it upgrades the binary and unit, and leaves an existing
# /etc/j-mon/agent.env and the spool alone.
#
# Access model: the agent runs as root and writes its spool under
# /var/lib/j-mon; the pull user reads it and deletes what it has collected.
# Both are in group `j-mon`, the directory is setgid so new files inherit the
# group, and both ends run with umask 007. No sudo is involved in a pull.
#
# Binary: /opt/j-mon/bin/j-mon-agent, which the unit runs; /usr/local/bin/j-mon-agent
# is a symlink to it so `ssh <host> j-mon-agent export` finds it on PATH.
#
# Deploys: with a deploy-user, /opt/j-mon/bin belongs to that user, so
# j-cicd-agent (running as it) can replace the binary atomically, and a
# sudoers rule lets it run exactly `systemctl restart j-mon-agent.service` and
# nothing else as root. That makes the deploy user able to choose what root
# runs here: give it to a user who could already become root (sudo or docker
# group), not to a restricted one. Without a deploy-user the directory stays
# root's and upgrades go through this script.
#
# Logs: the pull user joins `systemd-journal`, which reads the journal and
# nothing else, and journald gets a disk cap and persistent storage
# (journald-j-mon.conf). Docker's log driver is NOT changed here: that needs a
# Docker restart and recreated containers, so the script prints the steps
# instead (see docker-daemon.json).

set -eu

host_id=${1:?usage: sudo ./install.sh <host-id> [pull-user] [deploy-user]}
pull_user=${2:-${SUDO_USER:-}}
deploy_user=${3:-}
here=$(cd "$(dirname "$0")" && pwd)

if [ "$(id -u)" -ne 0 ]; then
    echo "install.sh: run as root (sudo)" >&2
    exit 1
fi
if [ -z "$pull_user" ]; then
    echo "install.sh: name the user the collector will SSH in as" >&2
    exit 1
fi
id "$pull_user" >/dev/null
# Re-running without a deploy-user keeps the one set up before, rather than
# quietly taking the directory back and breaking deploys.
if [ -z "$deploy_user" ] && [ -d /opt/j-mon/bin ]; then
    owner=$(stat -c %U /opt/j-mon/bin)
    if [ "$owner" != root ]; then
        deploy_user=$owner
        echo "keeping $deploy_user as the deploy user (owner of /opt/j-mon/bin)"
    fi
fi
bin_owner=root
if [ -n "$deploy_user" ]; then
    id "$deploy_user" >/dev/null
    bin_owner=$deploy_user
fi

install -d -m 0755 /opt/j-mon
install -d -m 0755 -o "$bin_owner" -g "$(id -gn "$bin_owner")" /opt/j-mon/bin
# Written beside it and renamed over it, like the agent does, so the running
# service never sees a half-written file.
install -m 0755 -o "$bin_owner" "$here/j-mon-agent" /opt/j-mon/bin/.j-mon-agent.new
mv -f /opt/j-mon/bin/.j-mon-agent.new /opt/j-mon/bin/j-mon-agent
ln -sfn /opt/j-mon/bin/j-mon-agent /usr/local/bin/j-mon-agent

sudoers=/etc/sudoers.d/j-mon-agent
if [ -n "$deploy_user" ]; then
    systemctl_path=$(command -v systemctl)
    tmp=$(mktemp)
    printf '# Written by j-mon install.sh: lets j-cicd-agent restart j-mon-agent after a deploy.\n%s ALL=(root) NOPASSWD: %s restart j-mon-agent.service\n' \
        "$deploy_user" "$systemctl_path" >"$tmp"
    if visudo -cqf "$tmp"; then
        install -m 0440 "$tmp" "$sudoers"
        echo "wrote $sudoers ($deploy_user may restart j-mon-agent.service)"
    else
        echo "install.sh: generated sudoers rule failed visudo -c; not installed" >&2
    fi
    rm -f "$tmp"
fi

getent group j-mon >/dev/null || groupadd --system j-mon
usermod -aG j-mon "$pull_user"

install -d -m 2770 -o root -g j-mon /var/lib/j-mon /var/lib/j-mon/spool
# Upgrades: make sure anything already there is shared the same way.
chgrp -R j-mon /var/lib/j-mon
chmod -R g+rwX,o-rwx /var/lib/j-mon

install -d -m 0755 /etc/j-mon
if [ ! -e /etc/j-mon/agent.env ]; then
    cat >/etc/j-mon/agent.env <<EOF
# j-mon-agent configuration. Restart after editing:
#   sudo systemctl restart j-mon-agent

# The key every sample is filed under. Never change it for this host.
J_MON_HOST_ID=$host_id

# Seconds between samples. Below 5 buys frequency, not per-process
# precision: per-process CPU comes from a 100 Hz tick, so at 2s it moves in
# 0.5-point steps. Agent cost at 2s is roughly 0.2% of one CPU.
J_MON_INTERVAL_SECS=2

# Uncollected data is capped here. Past half of it the oldest samples are
# thinned to one per J_MON_SPOOL_THIN_SECS; past all of it they are dropped.
J_MON_SPOOL_MAX_MB=200
J_MON_SPOOL_THIN_SECS=60

J_MON_TOP_PROCESSES=10
J_MON_PROCESS_IO=true
EOF
    echo "wrote /etc/j-mon/agent.env (host id: $host_id)"
else
    echo "kept existing /etc/j-mon/agent.env"
fi

# Logs live in journald; the pull user reads them through `j-mon-agent logs`.
usermod -aG systemd-journal "$pull_user"
install -d -m 0755 /etc/systemd/journald.conf.d
install -m 0644 "$here/journald-j-mon.conf" /etc/systemd/journald.conf.d/j-mon.conf
systemctl restart systemd-journald

install -m 0644 "$here/j-mon-agent.service" /etc/systemd/system/j-mon-agent.service
systemctl daemon-reload
systemctl enable j-mon-agent >/dev/null 2>&1
systemctl restart j-mon-agent

sleep 1
systemctl --no-pager --lines=5 status j-mon-agent || true
echo
echo "installed. $pull_user can now be pulled from with:"
echo "  j-mon pull $pull_user@<this host>"
echo "and its logs read with:"
echo "  ssh $pull_user@<this host> j-mon-agent logs --since -1h | j-mon logs"
echo "(a session already open as $pull_user must log in again to pick up the new groups)"
if [ -n "$deploy_user" ]; then
    echo
    echo "j-cicd deploys: add to $deploy_user's j-cicd-agent config:"
    echo "  - name: j-mon-agent"
    echo "    files: [{name: j-mon-agent, path: /opt/j-mon/bin/j-mon-agent}]"
    echo "    systemd: {unit: j-mon-agent.service, settle: 15s}"
fi

if command -v docker >/dev/null 2>&1; then
    driver=$(docker info --format '{{.LoggingDriver}}' 2>/dev/null || true)
    if [ "$driver" != "journald" ]; then
        echo
        echo "Docker logs to '${driver:-unknown}', not journald, so container logs won't reach j-mon-agent logs."
        echo "When a brief restart of every container is acceptable:"
        echo "  sudo cp $here/docker-daemon.json /etc/docker/daemon.json   # merge by hand if one exists"
        echo "  sudo systemctl restart docker"
        echo "  docker compose up -d --force-recreate                     # in each project"
        echo "Only containers created after the restart use the new driver."
    fi
fi
