#!/usr/bin/env bash
# Nexus FIX Bridge: guided setup on one Ubuntu server (live-test kit).
#
# Does Steps 3 to 6 of the technical guide by asking simple questions:
# installs Docker, makes the console certificate, fills in live.env and
# bridge.json, starts Nexus and creates the first admin login.
#
#   bash setup.sh            run it again at any time: it keeps what is set
#
# Secrets typed here go only into live.env on this server (readable by you
# only). Nothing is sent anywhere else.
set -euo pipefail

cd "$(dirname "$0")"
KIT="$PWD"

bold() { printf '\n\033[1m%s\033[0m\n' "$*"; }
ok() { printf '  \033[32m✓\033[0m %s\n' "$*"; }
warn() { printf '  \033[33m!\033[0m %s\n' "$*"; }
die() {
	printf '\n\033[31mStopped:\033[0m %s\n' "$*" >&2
	exit 1
}
ask() { # ask "question" default -> REPLY
	local q="$1" def="${2:-}"
	if [ -n "$def" ]; then
		read -r -p "  $q [$def]: " REPLY
		REPLY="${REPLY:-$def}"
	else
		read -r -p "  $q: " REPLY
	fi
	REPLY="$(printf '%s' "$REPLY" | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')"
}
yesno() { # yesno "question" default(y/n)
	local a
	while :; do
		read -r -p "  $1 [${2:-y}/$([ "${2:-y}" = y ] && echo n || echo y)]: " a
		a="${a:-${2:-y}}"
		case "$a" in [yY]*) return 0 ;; [nN]*) return 1 ;; esac
	done
}
randpw() { openssl rand -base64 96 | tr -dc 'A-HJ-NP-Za-km-z2-9' | cut -c1-"${1:-24}"; }

[ "$(id -u)" -ne 0 ] || die "run this as the normal user (ubuntu), not as root: bash setup.sh"
command -v python3 >/dev/null || die "python3 is missing (it comes with Ubuntu): sudo apt-get install -y python3"

cat <<'EOF'

  Nexus FIX Bridge: guided setup
  ------------------------------
  This asks a few questions, then installs and starts Nexus on this server.
  It takes about 15 minutes, most of it waiting. You can run it again at any
  time; it keeps what is already set unless you choose to change it.
EOF

# ---------------------------------------------------------------- 1. Docker
bold "1. Docker"
if ! command -v docker >/dev/null 2>&1 || ! sudo docker compose version >/dev/null 2>&1; then
	echo "  Installing Docker (about 2 minutes)..."
	sudo apt-get update -qq
	sudo apt-get install -y -qq docker.io docker-compose-v2 curl openssl >/dev/null
	sudo usermod -aG docker "$USER" || true
fi
DOCKER="docker"
docker info >/dev/null 2>&1 || DOCKER="sudo docker"
$DOCKER compose version >/dev/null 2>&1 || die "Docker Compose did not install. Send the screen to the developers."
ok "Docker ready"

# ---------------------------------------------------------------- 2. mode
bold "2. Demo or live"
CURRENT_DEMO="$(python3 -c 'import json;print(json.load(open("bridge.json"))["okx"]["demo"])')"
echo "  demo = OKX demo trading, no real money (do this first)"
echo "  live = a real OKX sub-account, with the safety caps"
ask "Type demo or live" "$([ "$CURRENT_DEMO" = True ] && echo demo || echo live)"
case "$REPLY" in
demo) MODE=demo ;;
live) MODE=live ;;
*) die "please answer demo or live" ;;
esac
if [ "$MODE" = live ]; then
	echo
	echo "  Live means every filled order is a REAL trade with real money on OKX."
	ask "To confirm, type LIVE in capital letters"
	[ "$REPLY" = LIVE ] || die "not confirmed; nothing changed. Run again and type demo for a test without money."
fi
ok "$MODE"

# ---------------------------------------------------------------- 3. names
bold "3. Console address"
PUBIP="$(curl -s --max-time 5 https://checkip.amazonaws.com || true)"
[ -n "$PUBIP" ] && echo "  This server's public IP address is $PUBIP"
SAVED_NAME="$(cat .console-name 2>/dev/null || true)"
ask "The console's web name (for example nexus.example.com)" "$SAVED_NAME"
NAME="$REPLY"
[[ "$NAME" =~ ^[A-Za-z0-9.-]+\.[A-Za-z]{2,}$ ]] || die "\"$NAME\" is not a web name like nexus.example.com"
echo "$NAME" >.console-name
RESOLVED="$(getent hosts "$NAME" | awk '{print $1}' | head -1 || true)"
if [ -z "$RESOLVED" ]; then
	warn "$NAME does not point anywhere yet. Ask whoever runs your DNS to point it to $PUBIP."
elif [ -n "$PUBIP" ] && [ "$RESOLVED" != "$PUBIP" ]; then
	warn "$NAME points to $RESOLVED, but this server is $PUBIP. Fix the DNS record first."
else
	ok "$NAME points to this server"
fi

# ---------------------------------------------------------------- 4. certificate
bold "4. HTTPS certificate for the console"
mkdir -p tls
HAVE_CERT=no
if [ -s tls/console.crt ] && [ -s tls/console.key ]; then
	SUBJ="$(openssl x509 -in tls/console.crt -noout -subject 2>/dev/null || true)"
	END="$(openssl x509 -in tls/console.crt -noout -enddate 2>/dev/null | cut -d= -f2 || true)"
	echo "  A certificate is already here ($SUBJ, valid until $END)."
	yesno "Keep it?" y && HAVE_CERT=yes
fi
if [ "$HAVE_CERT" = no ]; then
	echo "  A free certificate from Let's Encrypt is best (no browser warning)."
	echo "  It needs port 80 open for a minute: in the AWS console, EC2 > Security"
	echo "  groups > Inbound rules > Edit, add HTTP (port 80) from Anywhere."
	if yesno "Get a Let's Encrypt certificate now?" y; then
		read -r -p "  Open port 80 now, then press Enter to continue..." _
		sudo apt-get install -y -qq certbot >/dev/null
		if sudo certbot certonly --standalone --non-interactive --agree-tos --register-unsafely-without-email -d "$NAME"; then
			sudo cp "/etc/letsencrypt/live/$NAME/fullchain.pem" tls/console.crt
			sudo cp "/etc/letsencrypt/live/$NAME/privkey.pem" tls/console.key
			ok "certificate issued. You can close port 80 again."
			HAVE_CERT=yes
		else
			warn "Let's Encrypt failed (port 80 closed, or the name does not point here yet)."
		fi
	fi
	if [ "$HAVE_CERT" = no ]; then
		echo "  Making a self-signed certificate instead. The browser will warn once:"
		echo "  choose Advanced, then Proceed. Run this script again later for a real one."
		sudo openssl req -x509 -newkey rsa:2048 -nodes -days 90 -subj "/CN=$NAME" \
			-addext "subjectAltName=DNS:$NAME" -keyout tls/console.key -out tls/console.crt 2>/dev/null
		ok "self-signed certificate made"
	fi
	# The container runs as user 65532.
	sudo chown 65532:65532 tls/console.key tls/console.crt
	sudo chmod 600 tls/console.key
	sudo chmod 644 tls/console.crt
fi

# ---------------------------------------------------------------- 5. secrets
bold "5. OKX key, kept in AWS Secrets Manager"
PREFIX="$(python3 -c 'import json;print(json.load(open("bridge.json"))["secrets"].get("prefix",""))')"
REGION="$(python3 -c 'import json;print(json.load(open("bridge.json"))["secrets"].get("region",""))')"
VAULTREF="$(python3 -c 'import json;print(json.load(open("bridge.json"))["accounts"][0]["vault_ref"])')"
SECRET_NAME="$PREFIX$VAULTREF"
envget() { python3 - "$1" <<'PY'
import sys, re
key = sys.argv[1]
try:
    for line in open("live.env"):
        m = re.match(r"^\s*" + re.escape(key) + r"=(.*)$", line.rstrip("\n"))
        if m:
            v = m.group(1)
            if len(v) >= 2 and v[0] == v[-1] and v[0] in "'\"":
                v = v[1:-1]
            print(v)
            break
except FileNotFoundError:
    pass
PY
}
TOKEN="$(curl -s --max-time 3 -X PUT http://169.254.169.254/latest/api/token -H 'X-aws-ec2-metadata-token-ttl-seconds: 60' || true)"
ROLE=""
[ -n "$TOKEN" ] && ROLE="$(curl -s --max-time 3 -H "X-aws-ec2-metadata-token: $TOKEN" http://169.254.169.254/latest/meta-data/iam/security-credentials/ || true)"
if [ -z "$ROLE" ] || [[ "$ROLE" == *"<"* ]]; then
	cat <<EOF2

  This server has no AWS role yet, so Nexus cannot read the OKX key from AWS.
  In the AWS website, once:

  a) IAM > Roles > Create role > AWS service, EC2 > Next > Next >
     name it nexus-livetest > Create role.
  b) Open the role > Add permissions > Create inline policy > JSON, paste:

     {"Version":"2012-10-17","Statement":[
      {"Effect":"Allow","Action":"secretsmanager:GetSecretValue",
       "Resource":"arn:aws:secretsmanager:$REGION:*:secret:${PREFIX}*"},
      {"Effect":"Allow","Action":["secretsmanager:PutSecretValue","secretsmanager:CreateSecret"],
       "Resource":"arn:aws:secretsmanager:$REGION:*:secret:${PREFIX}fix/*"}]}

     Next > name it nexus-livetest-secrets > Create policy.
  c) EC2 > Instances > this server > Actions > Security > Modify IAM role >
     nexus-livetest > Update IAM role.
EOF2
	read -r -p "  Press Enter when done (or now, and fix it later: the console will say)..." _
else
	ok "AWS role: $ROLE"
fi
cat <<EOF2

  Also once: EC2 > Instances > this server > Actions > Instance settings >
  Modify instance metadata options > Metadata response hop limit: 2 > Save.
  (Nexus runs in a container and needs one extra hop to reach the role.)

  Then put the OKX key in AWS, on the AWS website (region $REGION):
  Secrets Manager > Store a new secret > Other type of secret, three rows:

     api_key      the API key from OKX
     secret_key   the secret key from OKX
     passphrase   the passphrase you chose on OKX

  Next > Secret name exactly:  $SECRET_NAME  > Next > Next > Store.
  (To change the key later: open that secret > Retrieve secret value > Edit.)

  The key must be: Read + Trade, Withdraw OFF, bound to IP ${PUBIP:-of this server}.
EOF2
read -r -p "  Press Enter to continue (Nexus will check the key when it starts)..." _

# Values made here once and then kept: changing the console key or the
# database password later would lock you out of what they protect.
keep_or_make() { # keep_or_make NAME LENGTH
	local v
	v="$(envget "$1")"
	if [ -z "$v" ] || [[ "$v" == CHANGE* ]]; then v="$(randpw "$2")"; fi
	printf '%s' "$v"
}
CONSOLE_KEY="$(envget BRIDGE_SECRET_CONSOLE_KEY)"
if [ -z "$CONSOLE_KEY" ] || [ "$CONSOLE_KEY" = CHANGE ]; then CONSOLE_KEY="$(openssl rand -base64 32)"; fi
DBPW="$(envget POSTGRES_PASSWORD)"
if [ -z "$DBPW" ] || [[ "$DBPW" == CHANGE* ]]; then DBPW="$(randpw 24)"; fi
CHECK_Q="$(keep_or_make BRIDGE_SECRET_FIX_OKX_LIVE_Q 24)"
CHECK_T="$(keep_or_make BRIDGE_SECRET_FIX_OKX_LIVE_T 24)"
FXC_Q="$(keep_or_make BRIDGE_SECRET_FIX_FXCUBIC_Q 24)"
FXC_T="$(keep_or_make BRIDGE_SECRET_FIX_FXCUBIC_T 24)"
CONFIRM=no
[ "$MODE" = live ] && CONFIRM=yes

umask 077
NX_CONFIRM="$CONFIRM" NX_FXC_Q="$FXC_Q" NX_FXC_T="$FXC_T" NX_CHECK_Q="$CHECK_Q" NX_CHECK_T="$CHECK_T" \
	NX_CONSOLE_KEY="$CONSOLE_KEY" NX_DBPW="$DBPW" python3 - <<'PY'
import os
e = os.environ
vals = {
    "BRIDGE_CONFIRM_LIVE_FUNDS": e["NX_CONFIRM"],
    "BRIDGE_SECRET_FIX_FXCUBIC_Q": e["NX_FXC_Q"],
    "BRIDGE_SECRET_FIX_FXCUBIC_T": e["NX_FXC_T"],
    "BRIDGE_SECRET_FIX_OKX_LIVE_Q": e["NX_CHECK_Q"],
    "BRIDGE_SECRET_FIX_OKX_LIVE_T": e["NX_CHECK_T"],
    "HUBSIM_QUOTE_PASSWORD": e["NX_CHECK_Q"],
    "HUBSIM_TRADE_PASSWORD": e["NX_CHECK_T"],
    "BRIDGE_SECRET_CONSOLE_KEY": e["NX_CONSOLE_KEY"],
    "POSTGRES_PASSWORD": e["NX_DBPW"],
    "BRIDGE_SECRET_DB_BRIDGE": "postgres://nexus:" + e["NX_DBPW"] + "@postgres:5432/nexus?sslmode=disable",
}
src = "live.env" if os.path.exists("live.env") else "live.env.example"
out, seen = [], set()
for line in open(src):
    k = line.split("=", 1)[0].strip()
    if k.startswith("BRIDGE_SECRET_OKX_"):
        continue  # OKX keys live only in AWS Secrets Manager
    if "=" in line and not line.lstrip().startswith("#") and k in vals:
        out.append(f"{k}='{vals[k]}'\n")
        seen.add(k)
    else:
        out.append(line)
for k, v in vals.items():
    if k not in seen:
        out.append(f"{k}='{v}'\n")
tmp = "live.env.tmp"
with open(tmp, "w") as f:
    f.writelines(out)
os.chmod(tmp, 0o600)
os.replace(tmp, "live.env")
PY
umask 022
ok "local secrets saved in live.env (only you can read it; no OKX key in it)"

# ---------------------------------------------------------------- 6. settings
python3 - "$MODE" <<'PY'
import os, re, sys
# Change only the two values, keeping the file's layout (so later updates
# of Nexus merge cleanly).
mode = sys.argv[1]
p = "bridge.json"
t = open(p).read()
t, n1 = re.subn(r'("demo"\s*:\s*)(true|false)', r"\g<1>" + ("true" if mode == "demo" else "false"), t, count=1)
i = t.index('"live_test"')
head, tail = t[:i], t[i:]
tail, n2 = re.subn(r'("enabled"\s*:\s*)(true|false)', r"\g<1>" + ("true" if mode == "live" else "false"), tail, count=1)
if n1 != 1 or n2 != 1:
    sys.exit("bridge.json: could not find okx.demo or live_test.enabled")
open(p + ".tmp", "w").write(head + tail)
os.chmod(p + ".tmp", 0o644)  # Nexus runs as another user inside its container
os.replace(p + ".tmp", p)
PY
chmod 644 bridge.json
ok "bridge.json set for $MODE"

# ---------------------------------------------------------------- 7. start
bold "6. Starting Nexus (the first time takes about 5 minutes)"
$DOCKER compose up --build -d
echo "  Waiting for the console..."
UP=no
for _ in $(seq 1 60); do
	if curl -sk --max-time 3 https://127.0.0.1:8443/api/info >/dev/null 2>&1; then
		UP=yes
		break
	fi
	if $DOCKER compose ps bridge 2>/dev/null | grep -qiE 'exited|restarting'; then break; fi
	sleep 3
done
if [ "$UP" != yes ]; then
	echo
	$DOCKER compose logs bridge --tail 15 || true
	die "Nexus did not start. The lines above say why; send them (and this screen) to the developers."
fi
if $DOCKER compose logs bridge --since 5m 2>/dev/null | grep -q "setup mode"; then
	warn "Nexus is up but NOT trading yet: the console's first page says why and what to do."
else
	ok "Nexus is running and trading is ready"
fi

# ---------------------------------------------------------------- 8. login
bold "7. Your admin login"
ask "Choose an admin username (letters and digits)" "admin"
ADMIN="$REPLY"
if OUT="$($DOCKER compose exec -T bridge nexus-fix-bridge -config /etc/nexus/bridge.json -create-user "$ADMIN" -role admin 2>&1)"; then
	echo "$OUT" | grep -v '^{' || true
else
	if echo "$OUT" | grep -qi "exists"; then
		warn "user $ADMIN already exists: sign in with your own password."
	else
		echo "$OUT" | grep -v '^{' || true
		warn "could not create the user (see above)"
	fi
fi

cat <<EOF

  Done.

  Console:  https://$NAME:8443
  Sign in with the username and one-time password above, then choose your
  own password and set up the authenticator app (guide, Step 6).

  If the console shows "Nexus is not trading", it says why (for example
  the OKX key) and has a Retry button: no more commands needed.

  Next: the checks in Step 7 of the guide, then FXCubic in Step 8 (the
  console's FIX Connections page makes the FXCubic passwords).

  The AWS security group must allow port 8443 from your office for the
  console, and 10538-10539 from FXCubic's addresses only.
EOF
