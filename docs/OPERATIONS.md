# Operations

## Production layout (lease mode)

- **Bridge nodes:** two (DR: a third), same config except `node_id` and
  `orders.clordid_prefix` (unique per node). `ha.mode: lease`
  (`configs/bridge.lease.example.json`).
- **NATS JetStream:** a 3-node cluster holding the journal (R3 stream), the
  shared FIX message store and the leader lease. Run the servers with
  `jetstream { sync_interval: always }` so an acknowledged write is on disk on
  a majority. The bridge needs no other shared state.
- **PostgreSQL:** queryable copy of the journal (orders, reports, fills
  unique per OKX tradeId), written by the active node moments after the
  journal. Not on the order path: if it is down, trading continues and the
  copy catches up (`okxbridge_journal_projection_lag`).

### What happens on failover (lease mode)

1. The active node renews a JetStream KV lease every TTL/6 (default TTL 3 s).
   If it cannot renew for TTL/2 it **fences itself**: nothing more goes to
   OKX, Logons are refused, the FIX ports close.
2. When the lease expires, a standby takes it (about one TTL after the old
   node's last renewal) and:
   - replays the journal to rebuild every order;
   - opens the FIX ports with the sessions' sequence numbers restored from
     JetStream, but refuses Logons for now;
   - resends any report the journal holds that never reached the FIX store;
   - reconciles with OKX (fills missed while no node was listening are
     reported once, PossResend=Y);
   - then accepts Logons. The Hub reconnects through its host list.
3. The Hub must re-send its MarketDataRequests after Logon (as it does
   after any reconnect). Quote-session sequence numbers jump forward and the
   gap is filled; nothing is resent there.

Planned switchover: `POST /api/ha/demote` on the active node (refused while
orders work unless `?force=1`). It releases the lease and stays out for
3 TTLs; a standby takes over. `POST /api/ha/promote` is refused in lease mode.

Journal unavailable (no JetStream majority): new orders, cancels and amends
are rejected with "journal unavailable"; OKX events are still applied and
reported; the node fences itself within TTL/2 because it cannot renew.

## Static mode (dev, single node)

`ha.mode: static` has no journal and no automatic failover. The sections
below on promote / demote apply to it.

## Nodes: active and standby

Run two nodes (DR: a third) with the same config except `node_id`,
`orders.clordid_prefix` (unique per node) and `ha.role`.

| | Active | Standby |
| --- | --- | --- |
| FIX ports (Quote / Trade / DropCopy) | listening | closed (the Hub's host list fails over) |
| OKX market data feeds | up | up (warm) |
| OKX order links | logged in | logged in (warm), never sends |
| Orders from the Hub | routed | n/a (no session); fenced |
| Cancel All After | renewed while the Trade session is up | never touched |
| Reconciliation | on reconnect and every 5 min | off |
| `/readyz` | 200 when a feed is up | 503 `standby` |

`GET /api/ha` shows the role, since when, and whether orders are fenced.

### Planned switchover (static mode)

1. On the active node: `GET /api/orders/open`. Cancel working orders from the
   Hub, or `POST /api/orders/cancel-all`.
2. Demote it: `POST /api/ha/demote` (refused with 409 while orders work; add
   `?force=1` only if you accept that OKX's Cancel All After will cancel them
   about `cancel_all_after_s` later).
3. Promote the standby: `POST /api/ha/promote`. It reconciles with OKX, then
   opens the FIX ports. The Hub reconnects through its host list.

### Unplanned (active node dead)

Confirm it is dead (or fenced off the network) before promoting the standby.
Static HA cannot stop two active nodes; `OKXBridgeSplitBrain` fires if it
happens. OKX's Cancel All After cancels the dead node's working orders
within `cancel_all_after_s`. The promoted node reports those fills or
cancels it learns about as unexplained (its order state is not shared until
the journal, milestone 7), and FIX sequence numbers are per node until then.

## Sub-accounts (sharding)

Each entry in `accounts` is an OKX sub-account with its own API key (vault
entry), order links, rate limit, Cancel All After and free-margin floor.
An order goes to its instrument's `account`, unless a rule in `routes`
matches first:

```json
"routes": [
  { "on_behalf_of": "B:42", "symbol": "BTCUSD", "account": "OKX-SUB-2" },
  { "on_behalf_of": "B:77", "account": "OKX-SUB-3" }
]
```

`GET /api/positions` shows each account's position per symbol (last OKX
read plus fills since) and the total per symbol across accounts.

## Pre-trade risk

Checked in this order for every new order (amends: kill switch, notional,
net position for the increase, client rate):

| Check | Setting | Reject text starts with |
| --- | --- | --- |
| Kill switch (global / symbol / client 115) | `POST /api/kill` | `kill switch` |
| Trading on/off, max quantity, price collar vs fresh OKX mid | `instruments[]` | `trading disabled`, `order quantity`, `price … from the OKX mid` |
| Max notional per order (instrument) | `instruments[].max_order_notional` | `order notional` |
| Max notional per order, notional per rolling minute, orders per second (client 115) | `risk.defaults`, `risk.clients` | `client limit:` |
| OKX account data fresh (< 60 s) | — | `OKX account … unknown or stale` |
| Free-margin floor (USD) | `accounts[].free_margin_floor` | `OKX account … free margin` |
| Net position per symbol per sub-account, worst case with working orders | `instruments[].max_net_position` | `net position limit` |
| OKX request limits | built in | `rate limit` |

The account poller reads every sub-account's balance and positions every
5 s on the active node. Spot position = the sub-account's balance of the
base currency; derivatives = net contracts × ctVal. Free margin = OKX `adjEq
− imr`, or `totalEq` for simple (cash) accounts.

**Kill switches**: `POST /api/kill` with `{"Scope":"global|symbol|client",
"Value":"BTCUSD or B:42","On":true,"Reason":"…","By":"name"}`. On: new
orders and amends in scope are rejected and working orders in scope are
cancelled at OKX. `"On":false` turns it off. Kill switches are journaled:
they survive restarts and failovers, and a node taking over cancels any
working order still in scope. `GET /api/risk` lists them.

**Reload**: edit the config file on every node, then `SIGHUP` or `POST
/api/risk/reload` on each. Routes, client limits, floors and per-instrument
limits and trading flags change at once; adding or changing accounts,
instruments or sessions needs a restart (the reload is refused). Each
reload is logged as `AUDIT` and journaled.

The admin API has no login yet (it arrives with the operations console):
bind it to localhost or the admin network only.

## Rate limits

The bridge enforces OKX's limits itself and rejects (39=8, or 35=9 for
cancels and amends) rather than queueing:

- per instrument: 60 new orders, 60 amends, 60 cancels per 2 s;
- per OKX account: `accounts[].max_orders_per_2s` new orders + amends
  (OKX's ceiling is 1000);
- buckets allow at most the limit in any 2 s window (burst = half the limit,
  refill = half per 2 s);
- bridge cancels (cancel-all, shutdown) are never dropped: they wait for
  headroom;
- WebSocket: at most 3 new connections per second per process, 480
  subscribe ops per hour per connection.

## Metrics and alerts

`GET /metrics` on the admin address (Prometheus format). Alert rules:
[`deploy/prometheus/alerts.yml`](../deploy/prometheus/alerts.yml); a test
checks that every metric they use is exported.

| Metric | Meaning |
| --- | --- |
| `okxbridge_active` | 1 on the active node |
| `okxbridge_fix_session_up{role}` | FIX session logged on |
| `okxbridge_okx_feed_up{feed}`, `okxbridge_okx_order_links_ready{account}` | OKX connectivity |
| `okxbridge_orders_total{event}`, `okxbridge_orders_open` | order flow |
| `okxbridge_order_rejects_total{reason}` | rejects by class (rate_limit, price_collar, stale_price, okx, …) |
| `okxbridge_order_stage_seconds{stage}` | latency: `fix_to_okx`, `okx_ack` |
| `okxbridge_rate_limit_headroom{bucket}` | requests left per bucket |
| `okxbridge_cancel_all_after_armed{account}`, `…_renewals_total` | dead-man switch |
| `okxbridge_reconciliation_*` | last success, unknown open orders |
| `okxbridge_marketdata_total{event}` | books in, published, stale pulls, crossed |
| `okxbridge_journal_enabled`, `okxbridge_orders_total{event="journal_errors"}` | write-ahead journal |
| `okxbridge_journal_projection_lag` | journal entries not yet in Postgres |
