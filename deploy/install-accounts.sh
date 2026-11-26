#!/usr/bin/env bash
# Install or update the Fuel account-mode service on the box. Idempotent. Run with sudo.
#   sudo deploy/install-accounts.sh <dir with fueld and fuel-store binaries>
# It installs code and the unit only. It never starts or restarts the service and never
# touches /etc/fuel/config.toml, /etc/fuel/env or the data under /var/lib/fuel.
set -euo pipefail
HERE=$(cd "$(dirname "$0")" && pwd)
BIN=${1:?usage: install-accounts.sh <dir with fueld and fuel-store>}
CODEX_SRC=${CODEX_SRC:-$(readlink -f /home/johannes/.local/bin/codex)}
FEEDER=${FEEDER:-johannes}   # the user whose backup job reads /var/lib/fuel-backup

id fuel >/dev/null 2>&1 || useradd --system --no-create-home --home-dir /var/lib/fuel --shell /usr/sbin/nologin fuel

install -d -o root -g root -m 0755 /opt/fuel
install -o root -g root -m 0755 "$BIN/fueld" /opt/fuel/fueld.new && mv /opt/fuel/fueld.new /opt/fuel/fueld
install -o root -g root -m 0755 "$BIN/fuel-store" /opt/fuel/fuel-store
install -o root -g root -m 0755 "$CODEX_SRC" /opt/fuel/codex
install -o root -g root -m 0755 "$(dirname "$CODEX_SRC")/codex-code-mode-host" /opt/fuel/codex-code-mode-host

install -d -o fuel -g fuel -m 0700 /var/lib/fuel /var/lib/fuel/accounts-root /var/lib/fuel/daemon /var/lib/fuel/codex
install -d -o root -g fuel -m 0750 /etc/fuel
# The backup copy: root writes it (fuel-backup-stage), the backup job of $FEEDER reads it.
install -o root -g root -m 0755 "$HERE/fuel-backup-stage" /opt/fuel/fuel-backup-stage
install -d -o root -g "$FEEDER" -m 2750 /var/lib/fuel-backup
install -o root -g root -m 0644 "$HERE/fuel.service" /etc/systemd/system/fuel.service
systemctl daemon-reload
echo "installed: $(/opt/fuel/fueld -version 2>/dev/null || echo fueld) ; $(/opt/fuel/codex --version)"
