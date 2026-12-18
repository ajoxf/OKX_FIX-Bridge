# Operations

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

### Planned switchover (static HA, this release)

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
