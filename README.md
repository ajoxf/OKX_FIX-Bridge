# Nexus FIX Bridge

A gateway that lets a **oneZero Hub** and an **FXCubic** bridge use **OKX** as a
FIX liquidity provider. To each counterparty, OKX looks like any other FIX LP:
a Quote (price) session and a Trade session in that counterparty's own FIX
dialect: oneZero (FIX 4.4, provider type `ONEZERO`) or FXCubic (FIX 4.3,
FXCubic FIX API v1.2.2), side by side on one bridge. On the OKX side the bridge speaks the OKX v5
API, **WebSocket first** for prices, orders and fills, and REST only for
instruments, reconciliation, the Cancel All After safety switch and fallback
cancels.

- Design: [`docs/DESIGN.md`](docs/DESIGN.md)
- Build brief and repo rules: [`CLAUDE.md`](CLAUDE.md)
- FXCubic integration: [`docs/FXCUBIC.md`](docs/FXCUBIC.md)
- Field mapping: [`docs/MAPPING.md`](docs/MAPPING.md) · Deviations: [`docs/DEVIATIONS.md`](docs/DEVIATIONS.md) · Conformance: [`docs/CONFORMANCE.md`](docs/CONFORMANCE.md)

## Status

| Area | What exists |
| --- | --- |
| Config | `internal/config`: JSON config, strict parsing (unknown fields rejected), validation incl. production guards (TLS on, vault secrets, no demo) |
| Secrets | `internal/secrets`: AWS Secrets Manager (instance role via IMDSv2, SigV4, no SDK) for production; env provider for dev/UAT only; credentials redact themselves when printed |
| OKX core | `internal/okx`: REST/WS signing, endpoints (port 443), instrument rules, exact size conversion (contracts via `ctVal`), tick checks, clOrdId generator, FIX→OKX order-type mapping, spot/margin request rules, cancel/reject reason text, public WS client (ping/pong, reconnect, resubscribe), book parsing |
| Instruments | `internal/instruments`: OKX rules for every configured symbol, hourly refresh, last good copy kept on failure |
| Market data | `internal/marketdata`: dual-feed arbitration, base-unit conversion, 100 ms latest-value-wins throttle, stale-price pull |
| Orders | `internal/orders`: single-owner router (IOC / FOK / limit / post-only / market), price collar vs fresh OKX mid, max qty, duplicate ClOrdID, back-pressure, lost-ack lookup, idempotent fills; private WS order links with a link pool |
| FIX acceptor | `internal/fixserver`: Quote / Trade / DropCopy sessions, constant-time Logon password check, passwords masked in logs; Quote: V → W / Y; Trade: D / F / G / H → 8 / 9 (115 echoed as 128); DropCopy mirrors every 8 |
| Lifecycle | Cancel (WS, REST fallback), native amend, status; Cancel All After while the Trade session is up; reconciliation on reconnect and every 5 min; ordered shutdown |
| Resilience | Active / standby nodes (standby warm, fenced, no FIX listener; admin promote / demote), OKX rate limits enforced in the bridge, Prometheus metrics and alert rules: see [`docs/OPERATIONS.md`](docs/OPERATIONS.md) |
| Journal & failover | Write-ahead journal on NATS JetStream, JetStream lease election with self-fencing, shared FIX message store (sequence numbers survive failover), replay + resend + reconcile on takeover, Postgres copy of orders / reports / fills: see [`docs/OPERATIONS.md`](docs/OPERATIONS.md) |
| Sharding & risk | Sub-accounts routed by client (115) / symbol, each with its own key, limits and Cancel All After; pre-trade risk (kill switches, notional, client rate, net position, free-margin floor), hot reload, positions report: see [`docs/OPERATIONS.md`](docs/OPERATIONS.md) |
| Performance & chaos | Group-commit journal writes, OKX clock sync, `cmd/loadtest` (+ short run in CI), chaos suite: see [`docs/OPERATIONS.md`](docs/OPERATIONS.md) ("Performance", "Chaos suite") |
| FXCubic dialect | FIX 4.3 sessions with Username + Password, reset on Logon, fill-or-kill all-or-nothing orders, client from tag 583, reports held across disconnects: see [`docs/FXCUBIC.md`](docs/FXCUBIC.md) |
| Hardening | Independent review and fixes ([`docs/REVIEW.md`](docs/REVIEW.md)), state snapshots, soak tool (`cmd/soak`, `make soak-short`), pprof, failover and DR drills ([`docs/DRILLS.md`](docs/DRILLS.md)) |
| Packaging | `Dockerfile` (distroless, non-root) and a full dev stack in [`deploy/compose`](deploy/compose/README.md) |
| Operations console | `internal/console`: HTTPS web console with built-in users, authenticator codes and roles (viewer / dealer / risk / admin); Monitor, Message Log (FIX ↔ OKX), Risk & Limits with approvals, kill switches, Exchanges (test / add / edit / disable OKX accounts, no key fields), Audit Log, Users: see [`docs/OPERATIONS.md`](docs/OPERATIONS.md) "Operations console" |
| Live testing | Live-test mode with hard caps and `cmd/live-check`: see [`docs/LIVE_TESTING.md`](docs/LIVE_TESTING.md) |
| Test tools | `internal/hubsim` + `cmd/hub-sim` (behaves like the Hub), `internal/okxfake` + `cmd/okx-fake` (fake OKX) |
| Binary | `cmd/nexus-fix-bridge` (`-create-user NAME -role ROLE` adds a console user): admin port `/healthz`, `/readyz`, `/metrics` (production); dev / UAT also the legacy unauthenticated API `/healthz`, `/readyz`, `/api/sessions`, `/api/marketdata`, `/api/orders`, `/api/orders/open`, `POST /api/orders/cancel-all`, `/metrics`, `/api/ha`, `POST /api/ha/promote`, `POST /api/ha/demote`, `/api/risk`, `/api/positions`, `POST /api/kill`, `POST /api/risk/reload` |

Next: WORM shipping of the audit trail, TLS on the FIX sessions, oneZero
spec conformance. See "Status" in `CLAUDE.md`.

FIX engine: quickfixgo v0.9.13, vendored with one patch in
[`third_party/quickfix`](third_party/quickfix/PATCHES.md).

## Run locally

`configs/bridge.example.json` runs a single node in static mode (no
journal). `configs/bridge.lease.example.json` is the production layout
(lease mode: NATS JetStream cluster + Postgres). Tests start embedded
JetStream servers themselves; Postgres tests run when
`OKXBRIDGE_TEST_PG_DSN` points at a database.

```sh
make check                      # gofmt, vet, tests with -race
make build

# 1. fake OKX (or skip and use the real OKX demo from the config)
./bin/okx-fake -listen 127.0.0.1:18443

# 2. the bridge; dev/UAT secrets come from env vars (never in production)
export BRIDGE_SECRET_FIX_OKX_LIVE_Q=quote-pw
export BRIDGE_SECRET_FIX_OKX_LIVE_T=trade-pw
export BRIDGE_SECRET_FIX_OKX_DROPCOPY=dropcopy-pw
export BRIDGE_SECRET_OKX_UAT_DEMO_API_KEY=fake-key        # okx-fake accepts these;
export BRIDGE_SECRET_OKX_UAT_DEMO_SECRET_KEY=fake-secret  # use your OKX demo key
export BRIDGE_SECRET_OKX_UAT_DEMO_PASSPHRASE=fake-pass    # against the real demo
./bin/nexus-fix-bridge -config configs/bridge.example.json -okx-base http://127.0.0.1:18443

# 3. a Hub-like client that subscribes and prints quotes
HUBSIM_QUOTE_PASSWORD=quote-pw HUBSIM_TRADE_PASSWORD=trade-pw ./bin/hub-sim -symbols BTCUSD,BTCUSD.perp
curl -s 127.0.0.1:8080/api/marketdata

# 4. order checks through the bridge (passive orders; -fill adds a round trip)
HUBSIM_QUOTE_PASSWORD=quote-pw HUBSIM_TRADE_PASSWORD=trade-pw ./bin/live-check -symbol BTCUSD -qty 0.001 -fill
```

A secret reference such as `okx/sub-01` maps to `BRIDGE_SECRET_OKX_SUB_01`
(single values) or `BRIDGE_SECRET_OKX_SUB_01_API_KEY` / `_SECRET_KEY` /
`_PASSPHRASE` (OKX keys). Production reads them from AWS Secrets Manager
with the EC2 instance role: see [`docs/OPERATIONS.md`](docs/OPERATIONS.md) "Secrets".

## Security notes

This repository is public. It contains no keys, passwords or counterparty
hosts. The oneZero LP FIX spec is under NDA and is kept out of the repo
(`.gitignore`).
