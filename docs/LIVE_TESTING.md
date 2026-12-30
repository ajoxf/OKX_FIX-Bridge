# Testing with a LIVE OKX account

The bridge can run against a real-money OKX account for testing, with hard
safety caps. Use this after the same tests pass on the OKX demo.

> **Real funds.** Every order in this mode is a real order on OKX. Keep the
> test sub-account's balance small, enough to cover a few minimum-size
> orders and fees.

## What protects you

| Guard | Where | Effect |
| --- | --- | --- |
| Config validation | `internal/config` | A non-production config with `okx.demo: false` will not start unless `live_test.enabled` is `true` with a per-order cap and a symbol list. `live_test` is refused in production. |
| Typed confirmation | `cmd/nexus-fix-bridge` | A LIVE config outside production starts only with `BRIDGE_CONFIRM_LIVE_FUNDS=yes` set. |
| Per-order value cap | order router | An order worth more than `live_test.max_order_notional` (quote currency, at the limit price or the OKX mid) is rejected before it reaches OKX. An admin can change the cap on the console's Symbols tab (Change cap…); it applies at once, is audited and replaces the file's value. |
| Symbol allow-list | order router | Only `live_test.symbols` may trade; anything else is rejected. |
| Normal limits | order router | `max_order_qty`, `price_collar_pct`, fresh-price check and `trading: false` per symbol still apply. |
| OKX key | OKX | Trade permission only, no Withdraw, bound to the test machine's IP. |

On a server with Docker, use the ready kit in `deploy/livetest` (Nexus,
Postgres, the operations console over HTTPS and the FXCubic sessions, with
the caps below); the steps here run the binary from the repository.

## One-time setup

1. On OKX, create a **dedicated sub-account** for live testing, in **net
   position mode**, and move a small balance into it.
2. Create an API key on that sub-account: **Trade** only, **Withdraw off**,
   bound to the test machine's public IP.
3. Store the key on the test machine. With the dev/UAT env provider:

   ```sh
   export BRIDGE_SECRET_OKX_LIVE_TEST_API_KEY=...       # from OKX
   export BRIDGE_SECRET_OKX_LIVE_TEST_SECRET_KEY=...
   export BRIDGE_SECRET_OKX_LIVE_TEST_PASSPHRASE=...
   export BRIDGE_SECRET_FIX_OKX_LIVE_Q=choose-a-quote-password
   export BRIDGE_SECRET_FIX_OKX_LIVE_T=choose-a-trade-password
   ```

   Never put these in the repo, a shared file, chat or email. Prefer a
   secrets manager on shared machines.
4. Copy `configs/bridge.livetest.example.json` and adjust:
   - `instruments[].max_order_qty`: the instrument's OKX minimum is enough.
   - `live_test.max_order_notional`: e.g. `100` (USDT).
   - `live_test.symbols`: start with `["BTCUSD"]`.
   - `okx.domain`: your account's region (`www.okx.com`, `eea.okx.com` + `okx.ws_host`, `us.okx.com` + `okx.ws_host`).

## Run

```sh
make build
BRIDGE_CONFIRM_LIVE_FUNDS=yes ./bin/nexus-fix-bridge -config configs/bridge.livetest.json
```

The log shows `LIVE TEST MODE` with the caps. Check the links:

```sh
curl -s 127.0.0.1:8081/api/orders      # links should be ready, e.g. {"OKX-LIVE-TEST":[2,2]}
curl -s 127.0.0.1:8081/api/marketdata  # feeds A and B up
```

Then run the order checks, the way the Hub would:

```sh
export HUBSIM_QUOTE_PASSWORD=$BRIDGE_SECRET_FIX_OKX_LIVE_Q
export HUBSIM_TRADE_PASSWORD=$BRIDGE_SECRET_FIX_OKX_LIVE_T

# 1. No-fill checks only (passive orders; nothing should trade)
./bin/live-check -symbol BTCUSD -qty 0.00001

# 2. When 1 passes: add one tiny real round trip (pays spread + fees)
./bin/live-check -symbol BTCUSD -qty 0.00001 -fill
```

Expected output: every line `PASS`. `live-check` exits non-zero on any
failure. With `-fill` it warns if the round trip did not leave the position
flat; flatten it in the OKX app.

Use a quantity at the instrument's OKX minimum (BTC-USDT spot: check `minSz`
in OKX's instrument data) that is also under `live_test.max_order_notional`.

## What live-check does

Without `-fill`, nothing should trade: a passive IOC and FOK (cancelled
unfilled), an order outside the price collar (rejected by the bridge), and a
passive GTC buy that is amended, queried and cancelled. With `-fill`, one tiny
buy and sell round trip.

## Current limits

- **Single node, no journal.** The live-test setup runs one node in static
  mode, so order state is in memory only. Do not restart it while an order
  is open. After a restart, it reports earlier fills it no longer knows as
  *unexplained* (drop copy, log, console). The journal and failover need
  the lease-mode layout in docs/OPERATIONS.md.
- **Net position includes what the sub-account already holds.** Keep only
  USDT in the test sub-account, or BTC already held blocks buys at
  `max_net_position`.
- **Cancel All After** cancels every open order of the sub-account about 15 s
  after the Hub (or hub-sim / live-check) disconnects. That is intended.
- On shutdown (Ctrl+C) the bridge cancels every working order before it logs
  out.

## Afterwards

- Stop the bridge (Ctrl+C) and confirm on OKX: no open orders, expected
  balance.
- Rotate or delete the test API key if the machine is shared.
