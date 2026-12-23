#!/usr/bin/env bash
# Soak test against okx-fake: builds the binaries, starts okx-fake and the
# bridge (configs/bridge.soak.json, short retention so memory must level
# off within minutes), runs cmd/soak for DURATION and prints its verdict.
#
#   scripts/soak.sh 10m          # short soak (CI runs 3m)
#   scripts/soak.sh 72h 50       # long soak at 50 orders/s on a server
#
# FIX passwords are random throwaway values generated for this run.
set -euo pipefail
DURATION=${1:-10m}
RATE=${2:-20}
cd "$(dirname "$0")/.."
GOTOOLCHAIN=${GOTOOLCHAIN:-local} go build -o bin/ ./cmd/nexus-fix-bridge ./cmd/okx-fake ./cmd/soak
rm -rf var/soak && mkdir -p var/soak
pw() { head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n'; }
export BRIDGE_SECRET_FIX_OKX_LIVE_Q=$(pw) BRIDGE_SECRET_FIX_OKX_LIVE_T=$(pw) BRIDGE_SECRET_FIX_OKX_DROPCOPY=$(pw)
export BRIDGE_SECRET_OKX_UAT_DEMO_API_KEY=fake-key BRIDGE_SECRET_OKX_UAT_DEMO_SECRET_KEY=fake-secret BRIDGE_SECRET_OKX_UAT_DEMO_PASSPHRASE=fake-pass
export HUBSIM_QUOTE_PASSWORD=$BRIDGE_SECRET_FIX_OKX_LIVE_Q HUBSIM_TRADE_PASSWORD=$BRIDGE_SECRET_FIX_OKX_LIVE_T
./bin/okx-fake -listen 127.0.0.1:18443 -retain 5m > var/soak/okx-fake.log 2>&1 &
FAKE=$!
sleep 1
./bin/nexus-fix-bridge -config configs/bridge.soak.json -okx-base http://127.0.0.1:18443 > var/soak/bridge.log 2>&1 &
BRIDGE=$!
trap 'kill $BRIDGE $FAKE 2>/dev/null || true; wait 2>/dev/null || true' EXIT
for i in $(seq 1 60); do
  ./bin/nexus-fix-bridge -check http://127.0.0.1:18080/readyz 2>/dev/null && break
  sleep 1
done
SAMPLE=10s
case "$DURATION" in *h) SAMPLE=1m ;; esac
./bin/soak -quote-port 18528 -trade-port 18529 -metrics http://127.0.0.1:18080/metrics \
  -duration "$DURATION" -rate "$RATE" -sample "$SAMPLE" -out var/soak/soak.csv
