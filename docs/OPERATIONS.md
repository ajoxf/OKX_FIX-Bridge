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

## Secrets (AWS Secrets Manager)

Production reads every secret from AWS Secrets Manager with the EC2
instance role; no key file or `.env` exists on the servers.

```json
"secrets": { "provider": "aws", "region": "ap-south-1", "prefix": "nexus/prod/" }
```

`endpoint` is optional (a VPC endpoint URL, https). Each reference in the
config is read as `prefix + reference`:

| Config reference | Secret name | Secret text |
| --- | --- | --- |
| `password_ref` of each FIX session, e.g. `fix/fxcubic_t` | `nexus/prod/fix/fxcubic_t` | the password, or `{"value": "..."}` |
| `vault_ref` of each OKX account, e.g. `okx/sub-01` | `nexus/prod/okx/sub-01` | `{"api_key": "...", "secret_key": "...", "passphrase": "..."}` |
| `storage.postgres_dsn_ref`, e.g. `db/bridge` | `nexus/prod/db/bridge` | the Postgres connection string |

Instance role policy (replace the account id; add `kms:Decrypt` on the key
if the secrets use a customer-managed KMS key):

```json
{
  "Version": "2012-10-17",
  "Statement": [{
    "Effect": "Allow",
    "Action": "secretsmanager:GetSecretValue",
    "Resource": "arn:aws:secretsmanager:ap-south-1:ACCOUNT_ID:secret:nexus/prod/*"
  }, {
    "Effect": "Allow",
    "Action": ["secretsmanager:PutSecretValue", "secretsmanager:CreateSecret"],
    "Resource": "arn:aws:secretsmanager:ap-south-1:ACCOUNT_ID:secret:nexus/prod/fix/*"
  }]
}
```

The second statement lets the console save FIX session passwords it makes
(Counterparties). Leave it out and passwords are changed in the vault by
the technical person instead. The role never gets write access to OKX keys
or to anything outside `fix/`.

Notes:

- Credentials come from `AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY` if
  set, else the instance role (IMDSv2). Do not set those variables in
  production; role credentials rotate by themselves and are refreshed
  5 minutes before they expire.
- In Docker on EC2, IMDSv2 needs one extra network hop:
  `aws ec2 modify-instance-metadata-options --instance-id <id>
  --http-put-response-hop-limit 2 --http-tokens required`.
- Secrets are read once at start and held in memory; error messages name
  the secret but never contain its text. A missing secret stops the start
  with "secret not found"; a policy problem says "access denied".
- Rotating an OKX key or FIX password: create the new key at OKX (trade
  only, IP-bound to the Elastic IPs), update the secret, restart the
  standby, switch over (`POST /api/ha/demote` on the active node), restart
  the old active node, then delete the old key at OKX. FIX passwords are
  agreed with the counterparty first.
- Dev and UAT may keep `"provider": "env"` (README "Run locally");
  production refuses it. With env, FXCubic passwords set in the console
  are kept in Postgres (`console_overlays`, name `fix_passwords`), sealed
  with the console key, and take precedence over the environment.

### FIX Connections page (FIX session details and passwords)

(Called Counterparties before; the API path is still `/api/counterparties`.)

The page lists every FIX session with what the counterparty types into its
LP settings (FXCubic: the ONEZERO provider): port, their Sender and Target
Comp IDs, FIX version, Enable SSL, and the live logon state. Nexus, as the
LP, sets the passwords:

1. an admin ticks the sessions, gives a reason and clicks **Make new
   passwords** (no approval step; audited as `fix.password.new`);
2. Nexus makes each password (24 characters, no look-alike letters),
   saves it in the vault (AWS Secrets Manager, or sealed in Postgres with
   the env provider) and shows it once to that admin, who reads it to the
   counterparty by phone; if the vault refuses, nothing changes;
3. the active node reloads the passwords at once and a standby at
   takeover: the next Logon must use the new password; sessions logged on
   stay connected.

Passwords are never listed, logged or audited. CompIDs and ports stay in
the settings file (they need a restart). The counterparty maps its own
instruments to the Nexus symbols on its side.

## Operations console

Every node serves the console (web pages and API) on `console.listen`,
over HTTPS. Users, sessions, the audit log, change requests and console
settings live in Postgres, so both nodes show the same; actions on orders
and kill switches go to the active node (a standby's console says so).

```json
"console": {
  "listen": "0.0.0.0:8443",
  "tls_cert_file": "/etc/nexus/tls/console.crt",
  "tls_key_file": "/etc/nexus/tls/console.key",
  "encryption_key_ref": "console/key",
  "allowed_networks": [],
  "idle_timeout": "30m",
  "max_session": "12h",
  "message_log_size": 20000
}
```

- **Certificate:** a certificate for the console's DNS name (company CA or a
  public one). Restart the node to load a renewed certificate (standby
  first, then switch over).
- **Encryption key:** `openssl rand -base64 32`, stored in Secrets Manager
  as `nexus/prod/console/key`. It encrypts the authenticator secrets in the
  database; keep a copy in the company's key escrow: without it every user
  has to set up their authenticator again (an admin resets them).
- **allowed_networks:** CIDRs allowed to reach the console (empty = any).
  Use the office and VPN ranges if possible.
- **First admin:** on a node, `nexus-fix-bridge -config <file>
  -create-user <name> -role admin` prints a one-time password. At first
  login the user chooses a password (12+ characters) and sets up an
  authenticator app; every later login needs password + 6-digit code. Add
  everyone else from the Users tab.

Roles (each includes the ones above it):

| Role | Can |
| --- | --- |
| viewer | see every tab except Audit Log and Users |
| dealer | turn kill switches on/off for a symbol, client or account (disable an account); cancel all orders |
| risk | global kill switch; read the audit log |
| admin | change limits; test, add and edit exchange accounts; enable an account; new counterparty passwords; switch over; manage users |

There is no approval step (agreed with the business): an admin's change
to limits or exchange accounts is applied when it is saved, stored with
its result and audited as `change.apply` with the reason. Limits apply at
once; account changes apply when each node restarts (standby first, switch
over, then the other). Kill switches act at once. The Approvals tab
appears only while a change requested by an earlier release still waits.

Login protection: 5 wrong attempts lock the user for 15 minutes; 20
attempts per 5 minutes per address are allowed; codes cannot be reused;
sessions end after `idle_timeout` without activity and after
`max_session` regardless; cookies are `Secure`, `HttpOnly`,
`SameSite=Strict`; every change needs the page's request token; the pages
load no outside code (strict Content-Security-Policy).

Audit: every login (also failed), action, refusal and approval is written
to `console_audit` (time, user, role, action, target, outcome, details,
address, node) and as an `AUDIT console` JSON log line.

Symbols: with `okx_markets` on, every OKX market of the listed types is
offered over FIX under its OKX name (BTC-USDT, XAU-USDT-SWAP,
BTC-USDT-250627; inverse contracts left out), with OKX's rules in FIX units
(smallest order, step, price tick) and OKX state; the list follows OKX's
hourly instrument refresh. FXCubic maps its instruments 1:1 to these names.
Prices flow for any market FXCubic subscribes to. Orders are accepted only
where an admin switched trading on (**Turn trading on…**: max order, max
net position, price collar, optional max order value); saved in Postgres
(`markets` overlay, on top of `risk.markets` in the file), applied at once
and audited. Cancels always go through. Settings holds Risk & Limits and
Users.

Speed: Monitor > Prices from OKX shows per symbol **OKX → Nexus** (OKX's
book time to receipt, corrected by the OKX clock offset) and **Nexus →
FIX** (receipt to sending, including the up-to-`throttle` wait that groups
updates), last / average over about 20 updates, plus updates per second
and the last send. Monitor > Order speed shows the latest 200 orders sent
to OKX: **FIX → OKX** (inside Nexus, includes the journal write), **OKX
answer** (written to first answer: network + OKX) and **Total** (FIX order
to final state); averages and maximums on top. The same stages are the
`okxbridge_order_stage_seconds` histograms in Prometheus.

Update (single-server kit): Monitor shows the version and waiting updates
from the host-side updater (`deploy/livetest/install-updater.sh`, systemd
path + 10-minute timer). **Update…** (admin, refused with working orders,
audited `node.update`) writes `update-request` in the shared folder
(`console.update_dir`); the updater fetches, `git pull --ff-only origin
main`, builds while Nexus runs, then `docker compose up -d`, and reports
progress in `status.json`. A failed build leaves the old version running.

Fills and fees: every OKX fill of a Nexus order is recorded with maker or
taker (OKX `execType` M / T) and OKX's fee for that fill (`fillFee`,
`fillFeeCcy`; negative = charged, positive = rebate): spot buys pay in the
base coin, spot sells in the quote coin, swaps and futures in the settle
coin. Source: the private orders channel; a fill whose push was missed is
taken from `/api/v5/trade/fills` at reconciliation, with its fee. Stored per
OKX trade in Postgres (`fills.liquidity`, `fee`, `fee_ccy`, unique per
tradeId) and shown on Monitor > Fills today (maker/taker count, fees by
coin, latest fills). Not sent to the counterparties over FIX (agreed). Without a journal (the
live-test kit) Nexus writes each fill to Postgres itself, with the
counterparty's symbol, ClOrdID, client and FIX quantity (queued, never
blocking the order path; retried until stored).

Orders tab: every counterparty order for a date range (UTC), with its
latest state (working, part filled, filled, cancelled, part filled and rest
cancelled, rejected, replaced), filled quantity, average price and the
reason Nexus or OKX gave; a summary of why orders did not fill (reasons
grouped, numbers left out); **Download CSV** (audited as `orders.export`).
Written by the active node after every report it sends (Postgres
`order_log`, migration 00004; one row per session, ClOrdID and day; off the
order path, retried); without a database, this node's last 2,000 orders.

Fills tab: every fill for a date range (UTC), filtered by symbol and maker
/ taker; totals (fills, maker / taker, fees by coin) and per symbol
(bought, sold, average prices); **Download CSV** (all rows, oldest first,
audited as `fills.export`). Without a database it shows what this node saw
since it started.
Check: the day's fees in Monitor match OKX's Trade history for the
sub-account (Orders > Order history > Trade history, fee column).

Message Log: the last `message_log_size` order messages of the node: FIX
in and out (no market data or heartbeats) and OKX order ops, pushes and
trade REST calls; passwords and OKX keys are masked. **Trace order**
follows one order across its FIX and OKX IDs.

Admin port (`admin.listen`): in production only `/healthz`, `/readyz`,
`/metrics` and `/debug/pprof`; the unauthenticated `/api/*` exists only in
dev and UAT. Keep the admin port on the internal network.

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
| Trading on/off, max quantity, price collar vs fresh OKX mid (marketable side only) | `instruments[]` | `trading disabled`, `order quantity`, `price … from the OKX mid` |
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
| `okxbridge_okx_clock_offset_seconds`, `…_last_sync_timestamp_seconds` | OKX clock sync |

## OKX clock

OKX refuses REST requests and WebSocket logins whose timestamp is more than
30 s from its clock (50102), and judges `expTime` by its own clock. Every
node measures the offset to `GET /api/v5/public/time` at start (before any
login) and every 5 minutes, and applies it to REST signatures, WS logins
and `expTime`. A failed sync keeps the last offset. Alerts:
`OKXBridgeClockSyncStale` (no sync for 15 min) and
`OKXBridgeClockOffsetLarge` (host more than 1 s off OKX: fix NTP; the bridge
already corrects for it).

## Performance

### How the order path is built for throughput

- **Group commit.** The order router takes up to 512 queued events at a
  time. Their journal records go to JetStream as one message (split at
  256 KB), acknowledged once by a majority; only then do the orders go to
  OKX and the reports to the Hub. Nothing leaves the bridge before its
  record is durable. If the message is refused, the orders in it are
  rejected ("journal unavailable") and nothing is sent. Records of one
  message share its `journal_seq` in Postgres.
- **Duplicate pushes skipped.** Every order link carries the orders channel,
  so each OKX push arrives once per link; exact repeats are dropped before
  the journal (`DupPushes` in the router stats).
- **Constant-time risk checks.** Working quantities are kept as running
  totals, and the per-minute notional and fills-since-snapshot sums use
  running totals with binary search, so pre-trade risk does not scan
  history.
- **FIX store.** On the Trade and DropCopy sessions each outbound message is
  one JetStream write (the stored message records the sequence number;
  the KV value is only written on explicit sets and resets).
- **quickfixgo patch.** quickfixgo v0.9.13 busy-spins its session goroutine
  under load (unbuffered outbound channel). The bridge builds against a
  vendored copy with a buffered channel:
  [`third_party/quickfix/PATCHES.md`](../third_party/quickfix/PATCHES.md).

### Load test

`cmd/loadtest` runs okx-fake, the bridge and a Hub-like initiator in one
process and sends IOC orders at a fixed rate; it reports throughput,
client round trip and `fix_to_okx` (FIX order received → OKX request
written) percentiles, heap and goroutines, and exits 1 on rejects,
unfinished orders or a rate below `-min-rate`.

```
go run ./cmd/loadtest -mode static -orders 20000 -rate 5000 -inflight 2000
go run ./cmd/loadtest -mode lease  -orders 20000 -rate 5000 -inflight 2000 \
    -jetstream nats://js1:4222,nats://js2:4222,nats://js3:4222
```

Without `-jetstream`, lease mode starts a 3-node JetStream cluster in the
same process. `make loadtest-short` (also in CI) runs a short pass of both
modes with lenient floors; `make bench` runs the journal benchmarks.

Measured in the 2-vCPU build sandbox (everything in one process, so the
bridge competes with okx-fake, the initiator and, in lease mode, three
JetStream servers for the same two cores):

| Mode | Offered | Completed | `fix_to_okx` p50 / p99 | Notes |
| --- | --- | --- | --- | --- |
| static (no journal) | 3,000/s | 3,000/s | 0.10 ms / 1.7 ms | |
| static | 5,000/s | 4,200/s | (queueing) | CPU saturated |
| lease (R3 journal + FIX store) | 300/s | 300/s | 0.5 ms / 4.9 ms | |
| lease | 1,000/s | ~700/s | (queueing) | CPU saturated by the 3 JetStream servers |

Journal alone (`make bench`, R3, same sandbox): one append at a time
≈ 5,800 records/s; group commit ≈ 160,000–200,000 records/s. An order
writes about 6 records, so the journal is no longer the limit.

Before release, run the lease-mode load test against the production
JetStream cluster on production-class hosts (`-jetstream`), with the bridge
on its own host. The target is 5,000 orders/s sustained across shards with
p99 `fix_to_okx` under 1 ms; record the result here.

## Chaos suite

Automated (`go test ./internal/bridge/`):

| Fault | Test | Expected |
| --- | --- | --- |
| Leader killed mid-order | `TestFailoverKillLeaderMidOrder` | standby active < 5 s, fill reported once, no sequence reset |
| Journal partitioned from the leader | `TestSplitBrainLeaderLosesJournal` | old leader fences itself, one active node |
| One market data feed lost | `TestChaosOneMarketDataFeedDrops` | quotes continue from the other feed, no pull; feed resubscribes |
| All OKX order links die mid-order, ack and push lost | `TestChaosOrderLinksDieMidOrder` | order resolved by lookup/reconciliation, fill reported once |
| Clock skew 45 s at start / 40 s jump mid-run | `TestClockSkewSyncedAtStart`, `TestClockSkewResync` | sync before login; expired orders rejected until resync |
| Journal disk full | `TestChaosJournalDiskFull` | orders rejected "journal unavailable"; nothing reaches OKX |

## State snapshots

The journal keeps 72 h (`storage.journal_max_age`). Kill switches and
resting orders can live longer, so the active node journals a snapshot of
its live orders and kill switches every `orders.snapshot_every` (default
1 h, at most a quarter of the retention) and right after each takeover. A
replay rebuilds them from the latest snapshot plus everything after it.

## Soak test

`scripts/soak.sh DURATION [RATE]` builds the binaries, starts okx-fake and
a bridge with `configs/bridge.soak.json` (short retention, so memory must
level off within minutes), drives orders through the oneZero sessions with
`cmd/soak`, samples the bridge's `/metrics` and prints a verdict: heap and
RSS after warm-up may grow at most 20 % + 16 MB, goroutines 10 % + 10,
every order must get a final report. CI runs 3 minutes (`make
soak-short`).

72-hour soak on a server: `scripts/soak.sh 72h 20` (20 orders/s stays
inside OKX's per-instrument limit for one symbol), or run `cmd/soak` against
any running bridge (`-metrics`, `-host`, ports and CompIDs as flags,
passwords in `HUBSIM_QUOTE_PASSWORD` / `HUBSIM_TRADE_PASSWORD`). The CSV
(`var/soak/soak.csv`) has one row per sample for a chart.

## Profiling

The admin API serves Go's profiler at `/debug/pprof/` (admin network
only), e.g. `go tool pprof http://127.0.0.1:8080/debug/pprof/heap`.

## Packaging

`Dockerfile` builds one image with `nexus-fix-bridge`, `okx-fake`,
`hub-sim` and `live-check` (static binaries, distroless base, non-root
user 65532, health check built into the binary: `nexus-fix-bridge -check
URL`). `deploy/compose/` runs a full trial: 3 JetStream nodes, Postgres,
two bridge nodes (active + standby), okx-fake and hub-sim. Deployment
guide: this file. Drills: `docs/DRILLS.md`.
