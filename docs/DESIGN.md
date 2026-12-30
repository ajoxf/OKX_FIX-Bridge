# OKX as an LP in oneZero: FIX to REST and WebSocket bridge

Dec 18, 2026 · @AJ

## Summary

Yes, this is buildable. The bridge is a small gateway that acts as a FIX 4.4 server to the oneZero Hub, using the same dual-session pattern as ATFX\_LIVE, and as an OKX v5 API client. The Hub keeps thinking it is talking to a FIX LP and never sees JSON.

- **What it does:** it presents a Quote session (`_Q`) and a Trade session (`_T`) to the Hub. On the OKX side it uses public WebSockets for the order book, the private WebSocket for orders and fills, and REST for instruments, reconciliation and the Cancel All After safety switch.
- **Lowest-risk route:** point a new provider in the Hub at the bridge with the same `ONEZERO` provider type that ATFX uses. The bridge then has to match one FIX dialect the Hub already supports, and nothing has to change inside the Hub.
- **Ask OKX first:** OKX does not publicly document a FIX gateway; its public API is REST and WebSocket only. Ask your OKX institutional contact whether a FIX or co-located gateway is available to you. If it is, much of this build goes away.
- **Size:** at institutional grade (replicated journal, failover, DR, pre-trade risk, load and chaos testing), expect about 4–6 months with a small senior team before production volume. A basic single-node v1 could pass oneZero UAT in about 6–10 weeks, but it is not fit for high volume.
- **Hard parts:** converting quantities (FIX base units vs OKX contracts for SWAP), mapping order IDs (OKX `clOrdId` is limited to 32 alphanumeric characters), per-instrument rate limits, and never losing a fill across reconnects.

## What the ATFX\_LIVE config tells us

In ATFX\_LIVE (`setting_type: provider_dualfix`, `type: ONEZERO`), the Hub is the FIX **initiator** and opens two separate sessions to the LP. The OKX bridge has to accept exactly that shape.

| Setting | Trade session | Price session | What the bridge must do |
| --- | --- | --- | --- |
| SenderCompID (Hub) | API-MentoMarkets\_T | API-MentoMarkets\_Q | Accept these as the counterparty CompIDs (new values for OKX, e.g. `API-MentoMarkets_OKX_T`) |
| TargetCompID (LP) | ATSolutions\_T | ATSolutions\_Q | The bridge’s own CompIDs, e.g. `OKXBridge_T` / `OKXBridge_Q` |
| Port | 10529 | 10528 | Two listening ports, one per session |
| Host list | 2 hosts (primary + DR) | 2 hosts (primary + DR) | Run an active/standby pair, so the Hub can fail over across the host list |
| SSL | on, certificate validation off | on, certificate validation off | Terminate TLS on the bridge; issue a real certificate and ask oneZero to turn validation on |
| Password | set (masked) | set (masked) | Check tag 554 on Logon, per session |
| Logon timeout | 10 s | 10 s | Answer Logon well inside 10 s; OKX login must not block FIX Logon |
| OnBehalfOfCompID override | on | — | Accept tag 115 and log it, so drop copy and reports can be traced to the end client or book |

Four notes:

- **Which dialect to copy:** `type: ONEZERO` means the Hub speaks oneZero’s own FIX LP dialect, not ATFX’s. Ask oneZero for the **“oneZero LP FIX specification” (Quote + Trade)** and the conformance test script. It is under NDA and is the one spec the bridge must match tag for tag.
- **How to apply changes:** the console says to disable and re-enable a provider for changes to take effect. Plan cut-overs (UAT → live, adding host-list entries) around that.
- **Certificate validation:** it is off today. The bridge will sit on your own network, so it can present a proper certificate, and validation can be switched on for the OKX provider.
- **Credentials:** the export redacted the passwords, which is good. Keep the bridge’s FIX passwords and OKX keys in a secrets manager, never in the repo.

## OKX API facts that shape the design

OKX exposes REST and WebSocket only, so these constraints decide how the bridge is built. They come from the [OKX v5 API docs](https://www.okx.com/docs-v5/en/), checked 18 Dec 2026 and again 24 Dec 2026 (REST host `openapi.okx.com`, cancelSource table, Cancel All After range 0 or 10–120 s at 1 request per second, account configuration fields).

| Constraint | OKX rule | Design consequence |
| --- | --- | --- |
| Order rate limit | WS place order: 60 requests per 2 s, keyed on user ID + instrument ID, shared with REST | One token bucket per instrument; reject (35=8, 39=8) rather than queue past the limit |
| Sub-account cap | 1,000 new or amend orders per 2 s per sub-account | One global bucket on top of the per-instrument ones |
| Client order ID | `clOrdId`: case-sensitive alphanumeric, max 32 characters | Generate our own ID and keep a persistent ClOrdID ↔ clOrdId ↔ ordId map |
| Quantity units | For SWAP/FUTURES, `sz` is a number of contracts; `ctVal` gives contract size | Convert FIX OrderQty (base units) ↔ contracts using cached instrument specs; reject quantities that aren’t whole lots |
| WS login | HMAC-SHA256 of timestamp + `GET` + `/users/self/verify`, Base64; expires 30 s after the timestamp | Sync clocks to OKX server time; log in again on every reconnect |
| Keep-alive | Connection drops after 30 s without data; send `ping`, expect `pong` | Ping every 20 s; treat a missing pong as down → market data stale → stop quoting |
| Subscribe limit | 480 subscribe/unsubscribe/login requests per connection per hour; 3 new connections/s per IP | Batch subscriptions; spread symbols across a few connections |
| Endpoints | Prod `wss://ws.okx.com/ws/v5/{public,private,business}`; demo `wspap.okx.com`; port 8443 is being retired in favour of 443 | Region- and environment-specific config; EEA accounts use `eea.okx.com`, US/AU use `us.okx.com` |
| Stale-request guard | Optional `expTime` (ms) on place and amend: OKX drops the request if it arrives late | Set expTime to about 500 ms–1 s so a delayed order can’t fill at a stale price |
| Kill switch | Cancel All After: `timeOut` 0 or 10–120 s, 1 request/s | Heartbeat it every \~5 s with timeOut 15 s; if the bridge dies, OKX cancels resting orders |
| API keys | Up to 20 bound IPs per key; unbound trade keys expire after 14 days of inactivity | Bind keys to the bridge’s egress IPs; use a dedicated sub-account; never grant the withdraw permission |

The two OKX doc screenshots referenced here (WS place order, Cancel All After) are attached at the end of this doc.

## Architecture

One service sits between the Hub and OKX. It holds all order state, so either side can reconnect without losing a fill.

```mermaid
flowchart LR
  Hub["oneZero Hub<br/>FIX initiator<br/>provider type ONEZERO"]
  subgraph Bridge["okx-fix-bridge"]
    FIX["FIX acceptor<br/>Quote :10528 / Trade :10529<br/>Drop copy :10530"]
    Core["Translation core<br/>market data, order router<br/>ID maps, qty to contracts<br/>rate limits, reconciler"]
    Store["Journal + Postgres<br/>orders, fills, instruments"]
    FIX <--> Core <--> Store
  end
  subgraph OKX["OKX v5 API"]
    Pub["Public WS<br/>books5 / bbo-tbt"]
    Priv["Private WS<br/>login, orders, fills<br/>place / amend / cancel"]
    Rest["REST<br/>instruments, reconciliation<br/>Cancel All After"]
  end
  Hub <-- "FIX 4.4 / TLS" --> FIX
  Core <-- "JSON / WSS" --> Pub
  Core <-- "JSON / WSS" --> Priv
  Core <-- "JSON / HTTPS" --> Rest
```

Prices flow from the OKX public WebSocket out of the Quote session. Orders enter on the Trade session, are stored, then go to OKX over the private WebSocket. Fills come back the same way and are copied to the drop copy session.

## Message mapping

Every FIX message the Hub sends maps to one OKX call, and every OKX push maps back to one FIX message. The final tag choices must follow oneZero’s LP spec; the mappings below are FIX 4.4 defaults.

### Market data (Quote session)

| FIX from Hub | OKX | FIX back to Hub |
| --- | --- | --- |
| MarketDataRequest 35=V, 263=1 (subscribe), 55=BTCUSD | public WS subscribe `books5` (or `bbo-tbt` for top of book) on `BTC-USDT` | MarketDataSnapshotFullRefresh 35=W with bid/ask levels (269=0/1, 270 px, 271 size in base units), throttled to e.g. 100 ms per symbol |
| 35=V, 263=2 (unsubscribe) | unsubscribe | — |
| Unknown symbol | — | MarketDataRequestReject 35=Y |
| OKX feed stale (more than \~2 s without an update, or WS down) | reconnect + resubscribe | Empty book or 35=Y, so the Hub stops routing to OKX; never stream a frozen price |

If you use full-depth `books`, validate OKX’s checksum on each update and resubscribe on a mismatch. Optional markup or spread can be applied here per symbol, but keep it off by default and let the Hub do pricing.

### Orders (Trade session)

| FIX from Hub | OKX call | FIX back to Hub |
| --- | --- | --- |
| NewOrderSingle 35=D, 40=2 limit, 59=3 IOC | WS `order`, `ordType: ioc`, `px`, `sz`, `tdMode` per symbol, `expTime` | 35=8 New (150=0), then Trade (150=F) per fill from the `orders` channel, then Canceled for any unfilled rest |
| 35=D, 59=4 FOK | `ordType: fok` | 150=F full fill or 150=4 Canceled |
| 35=D, 40=1 market | `ordType: market` (spot: set `tgtCcy` explicitly) | as above |
| 35=D, 59=1 GTC limit | `ordType: limit` (`post_only` if 18=6) | New, then fills over time |
| OrderCancelRequest 35=F | WS `cancel-order` by clOrdId | 150=4 Canceled, or OrderCancelReject 35=9 |
| OrderCancelReplaceRequest 35=G | WS `amend-order` (newSz/newPx) | 150=5 Replaced, or 35=9 |
| OKX reject (sCode ≠ 0) | — | 35=8 150=8 Rejected with 58=OKX sCode + sMsg |
| OrderStatusRequest 35=H | REST order details | 35=8 150=I |

Key rules: every fill carries a unique ExecID (OKX `tradeId`). LastPx/LastQty come from `fillPx`/`fillSz` converted to base units. Fee goes in a custom tag if the spec allows it. Partial fills report CumQty/LeavesQty from OKX `accFillSz`.

### Drop copy

There are two directions, and v1 needs only the first.

- **Bridge → risk or back office (FIX drop copy session):** a third, read-only FIX acceptor session that mirrors every ExecutionReport the bridge sends to the Hub. It also includes fills OKX reports that the Hub did not originate (manual trades on the same sub-account, liquidations, ADL), flagged in a custom tag, so position mismatches show up instead of hiding.
- **Reconciliation:** every N minutes, and on every reconnect, pull OKX fills (REST transaction details) and open orders. Diff them against the bridge’s store and emit any missed fills as late ExecutionReports, with PossResend=Y on the Trade session and on the drop copy.

The Hub’s own drop copy to your back office keeps working as it does today, because OKX looks like any other LP to it.

## Risks and open questions

| Risk | Mitigation |
| --- | --- |
| Lost or duplicated fill after a crash or WS drop | Persist every order event before acking to FIX; dedupe by tradeId; reconcile on every reconnect |
| Hub routes to a stale OKX price | Staleness watchdog pulls quotes; IOC/FOK plus `expTime` bounds slippage |
| Rate-limit bursts in fast markets | Per-instrument and sub-account token buckets; clean FIX reject, never a silent queue |
| Quantity or price precision errors | Instrument cache from `GET /api/v5/public/instruments`, refreshed hourly; round to `lotSz`/`tickSz`; property tests for unit conversion |
| Bridge outage leaves resting orders | OKX Cancel All After heartbeat; Hub host-list failover to a standby node |
| Credential leak | Trade-only key bound to IPs, dedicated sub-account, secrets manager, no withdraw permission |

Open questions to settle before building:

- [ ] Does OKX offer you a FIX or co-located gateway through your institutional account manager?
- [ ] Is redistributing OKX prices to your clients through the Hub allowed under the [OKX API Agreement](https://www.okx.com/help/okx-api-agreement) and your regulator (VARA in Dubai, if it applies)? This needs legal and compliance sign-off.
- [ ] Which OKX entity and API domain is the account on (global, EEA, US/AU)?
- [ ] Products for v1: spot only, or spot plus USDT perpetuals? This decides `tdMode` and the contract conversion.
- [ ] Symbol naming in the Hub (e.g. `BTCUSD` vs `BTC/USDT`) and whether a Hub symbol maps to spot or perp.
- [ ] Get the oneZero LP FIX spec, conformance script and a UAT Hub slot.

Rollout:

1. Build against OKX demo trading (`wspap.okx.com`, header `x-simulated-trading: 1`) with a QuickFIX initiator test harness that acts as the Hub.
2. Run oneZero UAT conformance against the bridge on the OKX demo.
3. Go live with small clip sizes on 2–3 symbols, with a dedicated live sub-account holding limited balance.
4. Widen symbols and size once reconciliation shows zero breaks for a full week.

## OKX connection: WebSocket first, REST as fallback

Everything time-critical goes over WebSocket. REST is used only for startup, checks, and as a backup path.

| Job | Primary | Fallback / use of REST |
| --- | --- | --- |
| Prices | Public WS order book (2 feeds) | None. If both feeds stop, prices are pulled; the bridge never polls REST for prices |
| Place / amend / cancel | Private WS `order`, `amend-order`, `cancel-order` | REST place is not used for new orders. REST cancel and mass cancel only if every WS order link is down |
| Order and fill updates | Private WS `orders` channel (pushed, no polling) | REST order lookup only to confirm an order whose WS reply never arrived |
| Instrument rules, balances, reconciliation | — | REST, on a schedule |
| Safety switch | — | REST Cancel All After, refreshed every 5 s |

## Where the OKX API keys go

OKX gives three values per key: API key, secret key and passphrase. They are added in one place only: **the company’s secrets vault** (e.g. HashiCorp Vault or AWS/Azure Secrets Manager), one entry per OKX sub-account.

1. The dealer or treasury creates the key on OKX (Trade only, Withdraw off, locked to the bridge’s IPs) and pastes it straight into the vault, or gives it to IT Security through the vault, never by email or chat.
2. In the bridge config, each sub-account points to its vault entry by name, e.g. `okx/sub-01`. The config file never holds the key itself.
3. At startup, and when a key is rotated, the bridge reads the key from the vault into memory, logs in to OKX, and shows the result on the Connectivity screen. The screen shows the vault entry name and status, never the key.
4. To rotate a key, an admin updates the vault entry and clicks “Reload key”. The bridge logs in with the new key on standby links first, then switches over without dropping orders.

The keys are not typed into the console, stored in a database or kept in a `.env` file in production.

## When an order is not filled

The bridge never decides on its own to chase, re-price or re-send an unfilled order. That decision belongs to oneZero’s routing rules, so the bridge reports the outcome exactly and quickly.

| Situation | What OKX does | What the bridge sends oneZero | What happens next |
| --- | --- | --- | --- |
| IOC, nothing fills | Cancels it at once (cancelSource 14) | ExecutionReport Canceled, CumQty 0, Text from OKX’s cancelSourceReason, e.g. “IOC order: unfilled part cancelled” | oneZero re-routes to another LP or rejects to the client, per its own rules |
| IOC, part fills | Fills part, cancels the rest | Fill report(s), then Canceled for the rest with LeavesQty 0 | Client gets the partial; oneZero may route the rest elsewhere |
| FOK, cannot fill in full | Cancels the whole order | Canceled, CumQty 0, reason in Text | As IOC |
| Limit GTC resting | Leaves it in the book | New, then fills as they happen | Stays working until filled, cancelled by oneZero, or the safety switch fires |
| Post-only would cross | Cancels it (cancelSource 31); since 20 Aug 2026 OKX pushes only “canceled”, with no “live” first | Canceled with “post-only would have taken liquidity” | oneZero decides whether to resend |
| Rejected (balance, size, price limit) | Rejects, sCode/sMsg | Rejected with OKX’s code and message in Text | No retry by the bridge |
| Arrived too late (expTime passed) | Drops it | Rejected “expired before reaching OKX” | Protects against filling at a stale price |
| No reply from OKX | Unknown | Nothing yet; the bridge looks up the order by its client order ID over the orders channel, then REST | Within a few seconds it reports the true state. If OKX never received it, it reports Rejected. It never guesses a fill |
| Bridge or link failure with orders resting | Cancel All After cancels them after 15 s | Canceled reports on reconnect, after reconciliation | No orphan orders left on OKX |

Every cancel reason uses OKX’s own `cancelSourceReason` text where available, so the dealer sees why in plain words.

## Lessons from the Stat\_Arb\_W3 execution code

I reviewed [ajoxf/Stat\_Arb\_W3](https://github.com/ajoxf/Stat_Arb_W3) for single-order execution only (`adapters/okx_adapter.py`, `adapters/okx_websocket.py`, `core/order_executor.py`, `core/reconcile.py`, `docs/order_test_suite_skill.md`), ignoring its spreads and two-leg logic.

**Worth reusing (real OKX gotchas it already solved):**

- **Contract conversion:** SWAP and dated FUTURES are both sized in contracts. It rounds down, never up, and rejects anything under 1 contract rather than inflating it.
- **Spot market buys:** in cash mode, `tgtCcy=base_ccy` is needed so `sz` means coins, not USDT. In cross-margin spot, `tgtCcy` is rejected (sCode 59110) and `ccy` is mandatory. A market buy’s `sz` is then read as USDT, so it blocks the order unless a USDT notional is given.
- **Hedge mode:** in long/short position mode, derivatives need `posSide`, and closing orders must pass it explicitly (sCode 51000 otherwise). It handles `reduceOnly` and sCode 51169, “no position to close”.
- **Number formatting:** it takes price and size precision from OKX’s original strings, because a float can print as `1e-08`, which OKX rejects.
- **Rate limits:** OKX signals them both as HTTP 429 and inside the JSON (codes 50011/50013).
- **Cancel reasons:** it maps the `cancelSource` code to text, but prefers OKX’s own `cancelSourceReason`, because OKX adds codes without documenting them.
- **Amend safety:** it re-checks status before touching an order, and only places a replacement if the cancel succeeded. That avoids duplicates.
- **Stale prices:** it clears cached prices after a WebSocket reconnect, so nothing acts on old prices.
- **Live order test suite:** real place, wait, then close or cancel on the OKX demo, for every order type, plus quick-cancel paths. Adopt it as the bridge’s pre-release conformance suite.

**Not fit for an institutional LP bridge (fixed in this design):**

- Orders go over REST only, and fills are found by polling every 250 ms. The bridge uses private WS order entry and the pushed orders channel.
- No `clOrdId`: after a timeout or network error the order can’t be looked up, so it may be lost or double-sent. The bridge sets and journals a `clOrdId` before sending.
- If a market order isn’t confirmed within about 0.9 s, it assumes a full fill at the requested size and a price of 0. The bridge never assumes a fill.
- Average price is read from `fillPx` (last fill) before `avgPx`, which is wrong on multi-fill orders. The bridge uses `avgPx` and per-fill `fillPx`/`fillSz`.
- Floats for size and price, and prices hard-rounded to 2 decimals. The bridge uses decimals and the instrument tick size.
- Two extra REST calls per order (instrument info, account mode). The bridge caches both, so the order path makes no REST calls.
- The ticker channel on port 8443 (being retired), and it gives up after 15 reconnects and falls back to REST or stale prices. The bridge uses the order book on 443, two feeds, never gives up, and pulls prices while down.
- No `expTime` and no Cancel All After.
- API keys typed into a web form and stored in plain text in SQLite, or in `.env`. The bridge uses the vault only.
- Cancel/replace re-pricing loops and “market-close the orphan” recovery are strategy behaviour. An LP bridge must not do this; oneZero owns routing decisions.

## Institutional-grade design

No system can promise zero failures, so the standard here is: **no single failure can lose, duplicate or mis-price a trade, and any failure is contained within seconds.** Each requirement below exists to meet that rule.

### Zero lost or duplicated fills

- **Write before acknowledging:** every inbound FIX order and every OKX fill is written to a replicated journal *before* anything is acknowledged. The journal is a 3-node Raft cluster (NATS JetStream or etcd-backed log) or Postgres with synchronous replication to a hot standby. A fill is only “done” when a majority of nodes hold it.
- **Exactly-once reporting:** OKX `tradeId` is a unique key, so a replayed or resent fill can never produce a second ExecutionReport.
- **Deterministic recovery:** on restart or failover, the new active node replays the journal, restores FIX sequence numbers, and reconciles open orders and fills against OKX before accepting a new order.
- **Continuous reconciliation:** compare bridge, OKX and oneZero fill totals every 60 s. Any break raises a P1 alert and pauses the affected symbol.

### No single point of failure

| Layer | Redundancy |
| --- | --- |
| Bridge nodes | Active + hot standby in the primary site, with a third node in a DR site. Leader election via the journal cluster; the standby takes over in under 5 s and the Hub reconnects through its host list. |
| Hub link | Two network paths (primary and DR host in the Hub’s host list), TLS with certificate validation on |
| OKX market data | Two independent public WebSocket connections per symbol group. The bridge uses whichever update arrives first and drops duplicates by sequence number. One feed dropping causes no gap. |
| OKX order entry | A pool of logged-in private WebSocket connections; an order goes on the least-loaded healthy one, with REST as the fallback for cancels |
| Journal / DB | 3 nodes across availability zones; backups every 15 min, tested restores |
| Time | chrony/PTP-synced clocks, alert at > 5 ms drift (OKX rejects signatures more than 30 s out) |

### Pre-trade risk controls (inside the bridge, before OKX)

- Maximum order size and notional per symbol, and per client or book (tag 115 / 1)
- Price collar: reject marketable limit prices (a buy above the mid, a sell below it) more than X% away from the current OKX mid; passive prices rest at any distance (agreed with the business)
- Notional-per-minute and order-rate throttles per client, below OKX’s limits
- Net position limit per symbol on the OKX sub-account
- Balance guard: stop accepting orders when free OKX margin falls below a floor
- Kill switches: per symbol, per client, and global (pull all prices, cancel all, block new orders), each one click and audited

### Capacity at high volume

OKX’s limits, not the bridge, set the ceiling. That’s 60 orders per 2 s per instrument and 1,000 per 2 s per sub-account. For higher flow:

- Ask OKX for a VIP/institutional tier with higher limits and a dedicated or co-located endpoint.
- Shard flow across several OKX sub-accounts. The bridge routes each Hub symbol or client to a sub-account and nets positions across them in reporting.
- Watch OKX’s fill-ratio-based limits: an IOC-heavy flow with low fill rates can lower your allowance.

Bridge targets, proven by load test before go-live: internal latency p99 under 1 ms from FIX in to OKX out, 5,000 orders/s sustained across shards, 500 symbols of market data, and 72 h soak tests without memory growth.

### Operations and audit

- **Audit trail:** every FIX message, OKX request and response, and dealer action is kept in WORM storage, in UTC to microseconds, for the retention period your regulator requires.
- **Monitoring:** 24/7 with paging on session down, stale price, reconciliation break, risk-limit hit, rejection spike, and latency over budget.
- **Upgrades:** crypto trades around the clock, so releases roll out by failing over to the upgraded standby, never by downtime. Every change goes through UAT and a second approver.
- **Readiness:** runbooks, quarterly failover and DR drills, chaos tests (kill a node, cut a feed, skew the clock), and independent code review of the order path.

## Build prompt for the new repo

Paste this into Claude Code in an empty repo, together with the oneZero LP FIX spec PDF and the ATFX\_LIVE export. The stack is Go with quickfixgo: a mature FIX acceptor with TLS, multiple sessions and persistent stores. Network latency to OKX and OKX’s rate limits set the speed ceiling, so a faster language would not change fills.

```markdown
# Build: okx-fix-bridge — OKX as a FIX liquidity provider for oneZero Hub (Go)

## Context
We run a oneZero Hub that connects to LPs as a FIX 4.4 INITIATOR using the provider type
"ONEZERO" (provider_dualfix): one Quote session and one Trade session, each with its own
SenderCompID/TargetCompID, port, password (tag 554), SSL, a 10 s logon timeout, a host list
for failover, and OnBehalfOfCompID (115) override enabled. Reference config: docs/ATFX_LIVE.json
(passwords redacted). Authoritative wire spec: docs/oneZero_LP_FIX_spec.pdf — when this prompt
and the spec disagree, THE SPEC WINS; list every deviation in docs/DEVIATIONS.md.

OKX has no FIX API. Build a gateway that is a FIX 4.4 ACCEPTOR to the Hub and an OKX v5
REST + WebSocket client, so the Hub can onboard OKX like any other FIX LP.

## Stack
- Go 1.23+, single module, standard layout (cmd/, internal/), Makefile, golangci-lint
- FIX: github.com/quickfixgo/quickfix (acceptor, TLS via SocketPrivateKeyFile/
  SocketCertificateFile, SQL or file message store); generate a custom data
  dictionary from the oneZero spec into spec/ONEZERO44.xml (custom tags allowed)
- OKX: github.com/coder/websocket (or gorilla/websocket) + net/http; encoding/json
  (or goccy/go-json); no third-party OKX SDK
- Money and quantities: github.com/shopspring/decimal ONLY — never float64
- Journal: NATS JetStream cluster (3 nodes, R3 streams, sync writes) as the write-ahead
  journal for every inbound order and OKX event, plus KV leases for leader election
- Persistence: PostgreSQL via jackc/pgx v5 (synchronous replica) for queryable state +
  goose migrations; WORM object storage for the audit trail
- Config: YAML (koanf or viper) + env vars; secrets ONLY from env / a secrets manager
- Concurrency: context.Context everywhere, errgroup for component lifecycles,
  one goroutine owns each WS connection (reader + writer loops), channels to the core
- Rate limiting: golang.org/x/time/rate token buckets
- Observability: log/slog JSON, Prometheus client_golang, /healthz and /readyz
- Tests: go test with -race, testify, testcontainers-go (Postgres), httptest + a fake OKX
  WS server, a quickfixgo INITIATOR test harness that behaves like the Hub

## Packages
1. internal/fixserver — quickfixgo acceptor + quickfix.Application implementation:
   - QUOTE session (e.g. TargetCompID OKXBridge_Q, port 10528)
   - TRADE session (e.g. TargetCompID OKXBridge_T, port 10529)
   - DROPCOPY session (read-only, port 10530), optional per config
   - FromAdmin: validate the Logon password (554) per session, reject unknown CompIDs;
     redact 554 in all logs; real TLS cert
2. internal/okx:
   - Public WS (wss://ws.okx.com/ws/v5/public) for books5 / bbo-tbt; private WS
     (/ws/v5/private) for login, orders and fills channels, and order/cancel-order/
     amend-order ops correlated by request id
   - REST client with HMAC-SHA256 signing (OK-ACCESS-KEY/SIGN/TIMESTAMP/PASSPHRASE)
   - Login sign = Base64(HMAC_SHA256(ts + "GET" + "/users/self/verify", secret)), ts in seconds
   - Clock sync with GET /api/v5/public/time; ping every 20 s, reconnect with backoff if
     no pong (30 s rule); re-login and resubscribe on every reconnect
   - Configurable base domain (www / eea / us) and DEMO mode (wspap.okx.com +
     x-simulated-trading: 1)
   - Rate limiters: per instrument 60 orders / 2 s (shared REST+WS), per sub-account
     1000 / 2 s, subscribe/login 480 / hour / connection, 3 connects / s / IP
   - Cancel All After heartbeat: POST /api/v5/trade/cancel-all-after timeOut=15 every 5 s
     while the trade session is up; timeOut=0 on clean shutdown
3. internal/instruments: load GET /api/v5/public/instruments (SPOT, SWAP), cache tickSz,
   lotSz, minSz, ctVal, ctValCcy, state; refresh hourly; symbol map from config
   (Hub symbol -> instId, instType, tdMode, qtyMode)
4. internal/marketdata: 35=V subscribe/unsubscribe -> OKX subscriptions; send 35=W full
   refresh (depth 1..5, throttle per symbol, default 100 ms, latest-value-wins, never a
   growing queue); sizes in base units; staleness watchdog (default 2 s) -> pull quotes
   and send 35=Y or an empty book; checksum validation when using full-depth books
5. internal/orders (Trade session):
   - 35=D -> OKX order. Map 40/59/18: limit+IOC->ioc, limit+FOK->fok, limit+GTC->limit,
     ExecInst 6->post_only, market->market (spot: set tgtCcy explicitly)
   - Generate OKX clOrdId (<=32 chars, [A-Za-z0-9]) and persist
     ClOrdID <-> clOrdId <-> ordId BEFORE sending; always set expTime (default 1000 ms)
   - 35=F -> cancel-order; 35=G -> amend-order; 35=H -> REST order lookup (150=I)
   - OKX orders/fills push -> 35=8 with correct 150/39, CumQty, LeavesQty, AvgPx,
     LastPx, LastQty, ExecID=OKX tradeId (unique), 58 text on rejects (OKX sCode/sMsg)
   - Quantity conversion: SPOT 1:1; SWAP contracts = qty / ctVal, must be a whole
     multiple of lotSz, else reject with a clear 58
   - Echo 115 OnBehalfOfCompID and 1 Account into reports and the drop copy
   - Duplicate ClOrdID -> reject; PossDupFlag handling per spec
   - Per-order state machine in one goroutine-safe owner (no shared mutable maps
     without a mutex); table-driven tests for every transition
6. internal/reconcile: on every private-WS reconnect and every 5 min, pull open orders and
   fills (last 3 days) via REST, diff against the DB, emit missed ExecutionReports
   (PossResend=Y), alert on unexplained OKX fills (manual trades, liquidation, ADL)
7. internal/dropcopy: mirror every 35=8 to the DROPCOPY session, plus unexplained OKX
   fills tagged with a custom tag
8. internal/admin (HTTP, bound to localhost/admin network only): status, sessions, open
   orders, cancel-all, enable/disable symbol, pause market data; serves the operations
   console (tabs: Monitor, Instruments and Limits, Connectivity, Settings).
   Settings > Exchanges: list of exchange accounts (name, exchange, environment
   live/demo, API domain www/eea/us, vault entry name, WS order links, max orders per
   2 s, Cancel All After timeout, routed symbols and books, status) with Test / Edit /
   Enable / Disable. "Add exchange account" picks an existing vault entry; it has NO
   key, secret or passphrase fields and never displays key material. Test connection
   checks: vault entry found, private WS login, trade on, withdraw off, IP-bound,
   position mode, clock offset, free balance. New or changed accounts save disabled
   and need a second admin's approval. Other Settings sections: risk defaults, market
   data (stale threshold, feeds), alerts and contacts, users and roles
   (viewer/dealer/risk/admin, SSO), audit log. Every change is audited.
9. cmd/okx-fix-bridge (main), cmd/hub-sim (Hub-like initiator harness), cmd/okx-fake

## Non-negotiables
- Never lose or double-report a fill: write the event to Postgres, then send FIX.
  Dedupe by tradeId (unique index).
- Never stream a stale price. Fail closed: when unsure, pull quotes and reject orders.
- No float64 for money or quantity. All times in UTC with ms precision.
- Secrets: OKX key (trade only, IP-bound, no withdraw), secret, passphrase and FIX
  passwords come from env/secret store and are redacted in logs.
- Graceful shutdown on SIGTERM: stop quoting -> reject new orders -> cancel open orders
  -> CAA timeOut=0 -> FIX Logout, all within a bounded timeout.
- Active / hot-standby / DR: three nodes, one leader via JetStream KV lease; the standby does not
  listen (or rejects Logon) so the Hub's host list fails over.
- go test -race clean; no goroutine leaks (go.uber.org/goleak in tests).

## Institutional requirements (zero lost fills, no single point of failure)
- Write-ahead: journal every 35=D/F/G and every OKX order/fill event to JetStream
  (majority ack) BEFORE acking on FIX or acting on it. Restart/failover = replay the
  journal, restore FIX seqnums, reconcile with OKX, THEN accept new orders.
- Exactly-once: OKX tradeId is the idempotency key end to end; ClOrdID dedupe per day.
- Failover: standby promoted in < 5 s; the old leader fences itself (lease lost = stop
  sending to OKX immediately). Hub reconnects via its host list. Test split-brain.
- Market data: 2 independent public WS connections per symbol shard; arbitrate first-
  arrival by OKX seqId, drop duplicates, detect gaps and resubscribe.
- Order entry: pool of N logged-in private WS connections, health-scored; REST
  fallback for cancel and order status.
- Sharding: route Hub symbols/clients to multiple OKX sub-accounts (config), each with
  its own key, limits and Cancel All After; aggregate positions for reporting.
- Pre-trade risk (configurable, hot-reloadable, audited): max qty and notional per
  order, price collar vs OKX mid (%), notional/minute and orders/second per client
  (tag 115/1), net position limit per symbol per sub-account, free-margin floor,
  kill switches per symbol / client / global.
- Back-pressure: bounded queues everywhere; when full, reject on FIX (39=8 with reason)
  rather than buffer. Never drop silently.
- Performance targets (prove with load tests in CI and before release): internal
  p99 < 1 ms FIX-in to OKX-out, 5,000 orders/s sustained across shards, 500 symbols
  of market data, zero allocations on the hot path where feasible, 72 h soak with
  flat memory.
- Observability: per-stage latency histograms, OKX rate-limit headroom, reconciliation
  breaks, rejects by reason, journal lag; alert rules shipped as code (Prometheus).
- Audit: every FIX message, OKX request/response and admin action, UTC microseconds,
  shipped to WORM storage; admin actions require login, role (viewer/dealer/admin)
  and are double-logged.
- Zero-downtime upgrades: drain + fail over to the upgraded standby; schema changes
  backward compatible for one release.

## OKX execution rules (WebSocket first)
- New orders, amends and cancels go over private WS ops only (order / amend-order /
  cancel-order, batch variants when available). REST is used for instruments,
  balances, reconciliation, Cancel All After, and as a fallback for cancel / mass-cancel
  / order lookup when every WS link is down. Never poll REST for fills or prices.
- Fills come only from the pushed WS orders channel (and fills channel if enabled).
- Every order carries a journaled clOrdId; on a missing WS ack, look it up by clOrdId
  (orders channel, then REST). NEVER assume a fill; if OKX has no record after the
  lookup window, report Rejected.
- Use avgPx for AvgPx and per-event fillPx/fillSz for LastPx/LastQty; dedupe by tradeId.
- Amend with native amend-order (never cancel/replace) and reconcile partial fills.
- The bridge never re-prices, chases or re-sends an unfilled order; it reports the
  outcome and oneZero decides. IOC/FOK leftovers -> 150=4 with OKX cancelSourceReason
  (fallback: cancelSource code map) in tag 58.
- OKX request gotchas to encode with tests: SWAP/FUTURES sz in contracts via ctVal,
  floor never round up, reject < 1 contract; spot cash-mode market BUY needs
  tgtCcy=base_ccy; cross-margin spot needs ccy and rejects tgtCcy (sCode 59110), and its
  market BUY sz is quote currency; long/short position mode needs posSide on derivatives
  (sCode 51000), closes pass it explicitly; reduceOnly + sCode 51169; format px/sz from
  OKX's tickSz/lotSz strings (no float printing, no 1e-08); rate limits arrive as HTTP
  429 and JSON codes 50011/50013; WS port 443 (8443 is being retired).
- Instrument info and account position mode are cached; the order path makes zero
  REST calls.
- API keys: read only from the secrets vault (one entry per sub-account, referenced by
  name in config); never from the UI, the database or .env in production. Support
  hot key rotation (log in new key on standby links, then switch).
- Live demo order suite (adapted from ajoxf/Stat_Arb_W3 docs/order_test_suite_skill.md,
  single-leg only): for each order type x side x instrument type, place -> fill ->
  close, and place -> cancel, against OKX demo through hub-sim; run before every release.

## Deliverables
- README (architecture diagram, run locally, config reference, runbook)
- Dockerfile (distroless, non-root) + docker-compose: bridge + Postgres + okx-fake + hub-sim
- Scenario tests: IOC partial fill, FOK no-fill, reject (insufficient balance), cancel
  race with fill, amend, WS drop mid-order then reconcile, stale feed, rate-limit reject,
  SWAP contract conversion, duplicate ClOrdID, bridge restart with resting order
- docs/MAPPING.md: every FIX tag <-> OKX field used, with units
- docs/DEVIATIONS.md and docs/CONFORMANCE.md (checklist for oneZero UAT)

## Plan of work (commit after each, with tests green)
1. Skeleton, config, Postgres schema, instrument service against OKX DEMO
2. quickfixgo acceptor + hub-sim; Logon/Heartbeat/Logout/ResendRequest
3. Market data end to end on DEMO (BTC-USDT spot)
4. Order routing IOC/FOK/limit/market + execution reports on DEMO
5. Cancel/amend/status, reconciliation, Cancel All After, drop copy
6. SWAP support + conversion, rate limiters, active/standby, metrics
7. Journal + leader election + failover with replay; multi-sub-account sharding;
   pre-trade risk engine and kill switches
8. Hardening: chaos suite (kill leader mid-order, partition the journal, drop one MD
   feed, kill OKX WS, clock skew, disk full), load tests to target, 72 h soak,
   pprof review, independent review of the order path, failover and DR drill runbook
Ask me before choosing anything the spec or this prompt leaves open.
```

## OKX API references

The WS place order endpoint: 60 requests per 2 s, keyed on user ID plus instrument ID, with the limit shared with REST.

See [OKX docs: WS / Place order](https://www.okx.com/docs-v5/en/#order-book-trading-trade-ws-place-order).

Cancel All After: the dead-man’s switch the bridge keeps refreshing while the Hub’s trade session is up.

See [OKX docs: POST / Cancel All After](https://www.okx.com/docs-v5/en/#order-book-trading-trade-post-cancel-all-after).

## Sources

- [OKX v5 API documentation](https://www.okx.com/docs-v5/en/), read 18 Dec 2026
- [OKX API Agreement](https://www.okx.com/help/okx-api-agreement)
- The ATFX\_LIVE oneZero provider export and console screenshots (kept out of this public repo; see docs/reference/onezero_provider_template.json)
