# Live-test kit: one server, a live OKX account, hard caps

Runs Nexus FIX Bridge and its Postgres on one Linux server with Docker, on a
**live OKX sub-account** (real funds) in live-test mode, with the operations
console over HTTPS and the FXCubic sessions. The step-by-step guide for the
technical team is the "Starting Nexus on a live OKX account" document; the
short version:

```sh
cd deploy/livetest
cp live.env.example live.env && chmod 600 live.env   # fill in every CHANGE
mkdir -p tls && cp /path/console.crt /path/console.key tls/
# edit bridge.json if needed: CompIDs, caps (FXCubic's username, passwords
# and symbol names can instead be set later in the console: Counterparties)
docker compose up --build -d
docker compose exec bridge nexus-fix-bridge -config /etc/nexus/bridge.json -create-user <name> -role admin
docker compose exec bridge live-check -symbol BTCUSD -qty 0.0001        # no-fill checks
docker compose exec bridge live-check -symbol BTCUSD -qty 0.0001 -fill  # one tiny round trip
```

Safety caps in `bridge.json` (all enforced before an order reaches OKX):

| Guard | Value in the kit |
| --- | --- |
| Start needs `BRIDGE_CONFIRM_LIVE_FUNDS=yes` in `live.env` | off (`no`) |
| Symbols allowed to trade (`live_test.symbols`) | BTCUSD |
| Value per order (`live_test.max_order_notional`) | 100 USDT |
| Size per order (`max_order_qty`) | 0.001 BTC |
| Net position per symbol (`max_net_position`) | 0.005 BTC, **including BTC already in the sub-account** |
| Price collar vs OKX mid | 0.5% |
| Client limits | 500 USDT per order, 2,000 USDT per minute, 20 orders per second |
| XAUUSD | prices only (`trading: false`) |

Keep only USDT in the test sub-account: BTC already held counts towards the
net position limit and blocks buys.

Secrets sit in `live.env` on the server (env provider; allowed outside
production). Production uses AWS Secrets Manager: docs/OPERATIONS.md.
