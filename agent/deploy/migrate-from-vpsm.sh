#!/bin/sh
#
# One-off: replace a mini-bot install (VPSM, the old name) with j-mon-agent.
# Run as root, from a directory holding everything install.sh needs:
#
#   sudo ./migrate-from-vpsm.sh
#
# Keeps the host id, settings, pull user and deploy user. The old agent is
# removed only once the new one is running. Its spool stays, because it may
# hold samples nobody collected and j-mon cannot read them.

set -eu

here=$(cd "$(dirname "$0")" && pwd)
old_env=/etc/vpsm/mini-bot.env
new_env=/etc/j-mon/agent.env

if [ "$(id -u)" -ne 0 ]; then
    echo "migrate-from-vpsm.sh: run as root (sudo)" >&2
    exit 1
fi
if [ ! -e "$old_env" ]; then
    echo "migrate-from-vpsm.sh: no $old_env; use install.sh on a fresh host" >&2
    exit 1
fi
host_id=$(sed -n 's/^VPSM_HOST_ID=//p' "$old_env")
if [ -z "$host_id" ]; then
    echo "migrate-from-vpsm.sh: no VPSM_HOST_ID in $old_env" >&2
    exit 1
fi

deploy_user=$(stat -c %U /opt/vpsm/bin)
[ "$deploy_user" = root ] && deploy_user=

if [ ! -e "$new_env" ]; then
    install -d -m 0755 /etc/j-mon
    sed 's/VPSM_/J_MON_/g; s/mini-bot/j-mon-agent/g' "$old_env" >"$new_env"
fi

"$here/install.sh" "$host_id" "${SUDO_USER:-}" "$deploy_user"

sleep 5
if ! systemctl is-active --quiet j-mon-agent; then
    echo "j-mon-agent is not running, so mini-bot was left in place." >&2
    echo "See: journalctl -u j-mon-agent" >&2
    exit 1
fi

systemctl disable --now mini-bot
rm -f /etc/systemd/system/mini-bot.service /usr/local/bin/mini-bot \
    /etc/sudoers.d/vpsm-mini-bot /etc/systemd/journald.conf.d/vpsm.conf
rm -rf /opt/vpsm /etc/vpsm
systemctl daemon-reload

echo
echo "mini-bot is removed. Its uncollected samples are still in /var/lib/vpsm."
echo "When you no longer want them:"
echo "  sudo rm -rf /var/lib/vpsm && sudo groupdel vpsm"
