# OKX FIX Bridge

A gateway that lets a **oneZero Hub** use **OKX** as a FIX liquidity provider.
To the Hub, OKX looks like any other FIX LP: a Quote session and a Trade
session (provider type `ONEZERO`). On the OKX side the bridge speaks the OKX v5
API, **WebSocket first** for prices, orders and fills, and REST only for
instruments, reconciliation, the Cancel All After safety switch and fallback
cancels.

- Design: [`docs/DESIGN.md`](docs/DESIGN.md)
- Build brief and repo rules: [`CLAUDE.md`](CLAUDE.md)
- Field mapping: [`docs/MAPPING.md`](docs/MAPPING.md) · Deviations: [`docs/DEVIATIONS.md`](docs/DEVIATIONS.md) · Conformance: [`docs/CONFORMANCE.md`](docs/CONFORMANCE.md)

## Status

**Milestone 1 (foundation) is complete:**

| Area | What exists |
| --- | --- |
| Config | `internal/config`: JSON config, strict parsing (unknown fields rejected), validation incl. production guards (TLS on, vault secrets, no demo) |
| Secrets | `internal/secrets`: vault-reference interface; env provider for dev/UAT only; credentials redact themselves when printed |
| OKX core | `internal/okx`: REST/WS signing, endpoints (port 443), instrument rules, exact size conversion (contracts via `ctVal`), tick checks, clOrdId generator, FIX→OKX order-type mapping, spot/margin request rules, cancel/reject reason text |
| FIX acceptor | `internal/fixserver`: quickfixgo acceptor with Quote / Trade / DropCopy sessions, constant-time Logon password check, passwords masked in message logs, status snapshot |
| Hub simulator | `internal/hubsim`, `cmd/hub-sim`: logs on like the oneZero Hub |
| Binary | `cmd/okx-fix-bridge`: runs the acceptor, admin API (`/healthz`, `/readyz`, `/api/sessions`), graceful shutdown |

Next: FIX session conformance with the oneZero spec, then market data
(milestone 3) and order routing (milestone 4). See "Plan of work" in
`CLAUDE.md`.

## Run locally

```sh
make check                      # gofmt, vet, tests with -race
make build

# dev/UAT secrets come from env vars (never in production)
export BRIDGE_SECRET_FIX_OKX_LIVE_Q=quote-pw
export BRIDGE_SECRET_FIX_OKX_LIVE_T=trade-pw
export BRIDGE_SECRET_FIX_OKX_DROPCOPY=dropcopy-pw
./bin/okx-fix-bridge -config configs/bridge.example.json

# in another terminal
HUBSIM_QUOTE_PASSWORD=quote-pw HUBSIM_TRADE_PASSWORD=trade-pw ./bin/hub-sim
curl -s 127.0.0.1:8080/api/sessions
```

A secret reference such as `okx/sub-01` maps to `BRIDGE_SECRET_OKX_SUB_01`
(single values) or `BRIDGE_SECRET_OKX_SUB_01_API_KEY` / `_SECRET_KEY` /
`_PASSPHRASE` (OKX keys). Production uses the vault provider only.

## Security notes

This repository is public. It contains no keys, passwords or counterparty
hosts. The oneZero LP FIX spec is under NDA and is kept out of the repo
(`.gitignore`).
