#!/usr/bin/env bash
# One-time install of the Nexus updater and the `nexus` command on the
# server. Run from the repository on the server:
#
#   sudo bash deploy/livetest/install-updater.sh
#
# After this, an admin updates Nexus from the console (Monitor > Update),
# or on the server with: nexus update
set -euo pipefail

[[ $EUID -eq 0 ]] || { echo "Run with sudo: sudo bash $0" >&2; exit 1; }
KIT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$KIT/../.." && pwd)"
RUN_AS="$(stat -c %U "$REPO")"
CTL="$KIT/control"
command -v python3 >/dev/null || apt-get install -y python3 >/dev/null
command -v flock >/dev/null || apt-get install -y util-linux >/dev/null

cat >/etc/nexus-updater.env <<EOF
REPO=$REPO
RUN_AS=$RUN_AS
BRANCH=main
EOF

# Shared with the container (user 65532 in the distroless image).
mkdir -p "$CTL"
chown 65532:65532 "$CTL"
chmod 775 "$CTL"

cat >/etc/systemd/system/nexus-updater.service <<EOF
[Unit]
Description=Nexus updater (checks GitHub; updates when the console asks)
After=network-online.target docker.service
Wants=network-online.target

[Service]
Type=oneshot
EnvironmentFile=/etc/nexus-updater.env
ExecStart=/bin/bash -c 'install -m 755 "\$REPO/deploy/livetest/nexus-updater.sh" /usr/local/lib/nexus-updater.sh && exec /usr/local/lib/nexus-updater.sh run'
TimeoutStartSec=30min
EOF

cat >/etc/systemd/system/nexus-updater.path <<EOF
[Unit]
Description=Start the Nexus updater when the console asks

[Path]
PathExists=$CTL/update-request
PathExists=$CTL/check-request
Unit=nexus-updater.service

[Install]
WantedBy=multi-user.target
EOF

cat >/etc/systemd/system/nexus-updater.timer <<EOF
[Unit]
Description=Check GitHub for Nexus updates every 10 minutes

[Timer]
OnBootSec=1min
OnUnitActiveSec=10min
Unit=nexus-updater.service

[Install]
WantedBy=timers.target
EOF

cat >/usr/local/bin/nexus <<EOF
#!/usr/bin/env bash
# nexus: everyday commands for the Nexus server.
set -euo pipefail
KIT="$KIT"
CTL="$CTL"
cd "\$KIT"
case "\${1:-help}" in
  status)  sudo docker compose ps; echo; python3 -c 'import json;d=json.load(open("'\$CTL'/available.json"));c=d["current"];print("Version:",c["commit"],c["date"][:10],"-",c["subject"]);print("Waiting updates:",len(d["available"]))' 2>/dev/null || true ;;
  logs)    sudo docker compose logs bridge --since "\${2:-10m}" ;;
  check)   sudo systemctl start nexus-updater.service; nexus status ;;
  update)  read -r -p "Update Nexus now? Working orders at OKX are cancelled when Nexus restarts. Type yes: " a
           [[ \$a == yes ]] || exit 1
           printf '{"id":"cli-%s","by":"%s"}' "\$(date -u +%Y%m%d-%H%M%S)" "\${SUDO_USER:-\$USER}" | sudo tee "\$CTL/update-request" >/dev/null
           sudo systemctl start nexus-updater.service
           python3 -c 'import json;d=json.load(open("'\$CTL'/status.json"));print(d["state"]+":",d["message"]);print("\n".join(d["log"][-15:]))' ;;
  restart) sudo docker compose restart bridge ;;
  *)       echo "nexus status | logs [10m] | check | update | restart" ;;
esac
EOF
chmod 755 /usr/local/bin/nexus

systemctl daemon-reload
systemctl enable --now nexus-updater.path nexus-updater.timer >/dev/null
systemctl start nexus-updater.service || true

echo "Updater installed."
if ! grep -q '"update_dir"' "$KIT/bridge.json"; then
  echo "Note: this bridge.json has no console update_dir yet; it arrives with the next update (git pull)."
fi
if [[ -f "$CTL/available.json" ]]; then
  python3 -c 'import json;d=json.load(open("'"$CTL"'/available.json"));c=d["current"] or {};print("Running version:",c.get("commit"),"-",c.get("subject"));print("Waiting updates:",len(d["available"]))'
fi
echo "Restart Nexus once so the console sees the Update button:  cd $KIT && sudo docker compose up -d"
