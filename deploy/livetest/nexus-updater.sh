#!/usr/bin/env bash
# Nexus updater: runs on the server (not in the container), started by
# systemd (install once: sudo bash deploy/livetest/install-updater.sh).
#
#   nexus-updater.sh check   fetch from GitHub and list the waiting changes
#   nexus-updater.sh run     check; then update if the console asked for it
#
# It talks to the console only through files in deploy/livetest/control
# (mounted into the container). Whatever those files contain, it runs only
# these commands: git fetch / git pull --ff-only from origin main, and
# docker compose up --build -d for this kit.
set -euo pipefail

CONF=/etc/nexus-updater.env
[[ -r $CONF ]] && . "$CONF"
: "${REPO:?REPO not set in $CONF}"
: "${RUN_AS:?RUN_AS not set in $CONF}"
KIT="$REPO/deploy/livetest"
CTL="$KIT/control"
BRANCH="${BRANCH:-main}"
LOCK=/run/nexus-updater.lock

exec 9>"$LOCK"
flock -n 9 || exit 0 # one run at a time

git_() { sudo -u "$RUN_AS" -H git -C "$REPO" "$@"; }

# json_write FILE: writes stdin (JSON built by python) atomically, readable
# by the container.
json_write() {
	local tmp="$1.tmp.$$"
	cat >"$tmp"
	chmod 644 "$tmp"
	mv -f "$tmp" "$1"
}

check() {
	local err=""
	if ! out=$(git_ fetch --quiet origin "$BRANCH" 2>&1); then
		err="git fetch failed: ${out:0:300}"
	fi
	{
		git_ log -1 --format='%H%x09%cI%x09%s' HEAD
		echo "---"
		git_ log --format='%H%x09%cI%x09%s' "HEAD..origin/$BRANCH" 2>/dev/null | head -100 || true
	} | ERR="$err" python3 -c '
import json, os, sys, datetime
cur, avail, seen = None, [], False
for line in sys.stdin.read().splitlines():
    if line == "---":
        seen = True
        continue
    p = line.split("\t", 2)
    if len(p) != 3:
        continue
    c = {"commit": p[0][:12], "date": p[1], "subject": p[2][:200]}
    if seen:
        avail.append(c)
    else:
        cur = c
print(json.dumps({"current": cur, "available": avail, "error": os.environ.get("ERR", ""),
                  "checked_at": datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")}))
' | json_write "$CTL/available.json"
}

LOG=""
status() { # status STATE MESSAGE
	printf '%s\n' "$LOG" | ID="$ID" BY="$BY" STARTED="$STARTED" FROM="$FROM" TO="${TO:-}" STATE="$1" MSG="$2" python3 -c '
import json, os, sys, datetime
e = os.environ
fin = "" if e["STATE"] == "running" else datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
log = [l[:300] for l in sys.stdin.read().splitlines() if l.strip()][-200:]
print(json.dumps({"id": e["ID"], "state": e["STATE"], "by": e["BY"], "started": e["STARTED"], "finished": fin,
                  "from": e["FROM"], "to": e["TO"], "message": e["MSG"], "log": log}))
' | json_write "$CTL/status.json"
}

say() { LOG+="$(date -u +%H:%M:%S) $*"$'\n'; status running "$1"; }

update() {
	local req="$CTL/update-request"
	[[ -f $req ]] || return 0
	mv -f "$req" "$CTL/update-request.taken"
	# Only an id and a user name are used from the request, cleaned.
	ID=$(python3 -c 'import json,re,sys; d=json.load(open(sys.argv[1])); print(re.sub(r"[^A-Za-z0-9-]","",str(d.get("id","")))[:40])' "$CTL/update-request.taken" 2>/dev/null || echo bad)
	BY=$(python3 -c 'import json,re,sys; d=json.load(open(sys.argv[1])); print(re.sub(r"[^A-Za-z0-9._@-]","",str(d.get("by","")))[:40])' "$CTL/update-request.taken" 2>/dev/null || echo unknown)
	rm -f "$CTL/update-request.taken"
	STARTED=$(date -u +%Y-%m-%dT%H:%M:%SZ)
	FROM=$(git_ rev-parse --short=12 HEAD)
	TO=""
	say "update started by $BY (from $FROM)"

	# Local edits: bridge.json is set aside (copy kept), anything else stops.
	local other
	other=$(git_ status --porcelain --untracked-files=no | grep -v ' deploy/livetest/bridge.json$' || true)
	if [[ -n $other ]]; then
		LOG+="$other"$'\n'
		status failed "files changed by hand on the server; nothing was updated (ask the technical team)"
		return 0
	fi
	if [[ -n $(git_ status --porcelain --untracked-files=no -- deploy/livetest/bridge.json) ]]; then
		local bak="$CTL/bridge.json.before-$ID"
		cp "$KIT/bridge.json" "$bak"
		chmod 644 "$bak"
		git_ checkout -- deploy/livetest/bridge.json
		say "your edited bridge.json was set aside: control/$(basename "$bak")"
	fi

	if ! out=$(git_ pull --ff-only origin "$BRANCH" 2>&1); then
		LOG+="$out"$'\n'
		status failed "could not download the update; nothing was changed"
		return 0
	fi
	TO=$(git_ rev-parse --short=12 HEAD)
	chmod 644 "$KIT/bridge.json"
	say "downloaded $TO; building (a few minutes, Nexus keeps running)"

	if ! out=$(cd "$KIT" && docker compose build bridge 2>&1); then
		LOG+="$(printf '%s\n' "$out" | tail -40)"$'\n'
		status failed "the new version did not build; Nexus keeps running the old one ($FROM)"
		return 0
	fi
	say "built; restarting Nexus (about 30 seconds)"
	if ! out=$(cd "$KIT" && docker compose up -d 2>&1); then
		LOG+="$(printf '%s\n' "$out" | tail -40)"$'\n'
		status failed "restart failed; see the log"
		return 0
	fi
	check || true
	status done "updated from $FROM to $TO"
}

mkdir -p "$CTL"
case "${1:-run}" in
check) check ;;
run)
	check || true
	update
	rm -f "$CTL/check-request"
	;;
*)
	echo "usage: $0 check|run" >&2
	exit 2
	;;
esac
