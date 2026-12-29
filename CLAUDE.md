# CLAUDE.md — Nexus FIX Bridge (repo okx-fix-bridge)

This repository builds Nexus FIX Bridge, an institutional-grade gateway that
lets a oneZero Hub and an FXCubic bridge use OKX as a FIX liquidity provider.
Each counterparty speaks its own FIX dialect on its own sessions
(docs/FXCUBIC.md for FXCubic). Read `docs/DESIGN.md` before changing
anything; it is the agreed design. The build brief below is authoritative for
scope and rules.

## Working rules for this repo

- Go 1.24, module `github.com/ajoxf/OKX_FIX-Bridge`. Run `make check`
  (gofmt, vet, `go test -race`) before every commit; all tests must pass.
- Work milestone by milestone ("Plan of work" below). One milestone per PR.
- Never commit secrets, real OKX keys, FIX passwords, or counterparty
  hosts/IPs. This repository is public.
- Money and quantities use `github.com/shopspring/decimal`, never float64.
- The bridge never guesses a fill, never re-prices or chases an unfilled order,
  and never rounds a client's size or price silently: it rejects with a reason.
- The oneZero LP FIX spec (`docs/oneZero_LP_FIX_spec.pdf`, under NDA, not in
  this public repo) wins over this brief; record every deviation in
  `docs/DEVIATIONS.md`.
- `golang.org/x/*` modules are pinned to their GitHub mirrors in `go.mod` so
  restricted build environments work. Leave those `replace` lines in place.

## Status

Done:
- Milestones 1–2 (first part): config + validation, secrets interface (env
  provider for dev/UAT), OKX signing / endpoints / instrument parsing and exact
  size conversion / clOrdId / order-type mapping / cancel reasons, FIX acceptor
  with Quote, Trade and DropCopy sessions and password logon (passwords masked
  in logs), hub-sim, admin status API.
- Milestone 3 (market data), tested against `okx-fake`: instrument cache
  (REST, hourly refresh, keeps last good), dual OKX public WS feeds (books5 /
  bbo-tbt, ping/pong, reconnect + resubscribe), market data engine
  (arbitration, base-unit conversion, 100 ms latest-value-wins throttle, stale
  pull), Quote session V/W/Y, `internal/bridge` wiring, `cmd/okx-fake`.

- Milestone 4 (order routing), tested against `okx-fake`: private WS order
  links (login, orders channel, order op, reconnect), link pool (never
  resends after an uncertain write), signed REST order lookup and account
  config (net mode required), single-owner order router (IOC/FOK/limit/
  post-only/market, price collar vs fresh mid, max qty, duplicate ClOrdID,
  back-pressure, lost-ack lookup, idempotent fill accounting), Trade session
  D → 8 with 115 → 128. Live-test mode for real OKX accounts (config guard,
  typed confirmation, per-order value cap, symbol allow-list) and
  `cmd/live-check` (docs/LIVE_TESTING.md).
- Milestone 5, tested against `okx-fake`: Cancel (F → WS cancel-order, REST
  fallback), Replace (G → native amend-order), Status (H → 150=I),
  OrderCancelReject (9), Cancel All After heartbeat tied to the Trade session,
  reconciliation on every link reconnect and every 5 min (lookups, open
  orders, 3-day fills; PossResend; unexplained-fill alerts), drop copy session
  (mirror + custom tags 20001/20002 in spec/ONEZERO44.xml), ordered shutdown
  (reject new → cancel working → CAA 0 → Logout), admin open orders and
  cancel-all.
- Milestone 6: OKX rate limits enforced in the router (60/2 s per
  instrument for orders, amends, cancels; per-account limit; window-safe
  buckets; bridge cancels queue for headroom), 3 connects/s and 480
  subscribes/hour/connection on WS; orders refused on non-live instruments;
  cancelSource fallback text corrected from OKX's changelog; active/standby
  (`internal/ha` static elector, router fencing, standby keeps OKX warm and
  closes FIX ports, admin promote/demote, reconcile before promotion);
  Prometheus `/metrics` (stage latency histograms, rejects by class,
  rate-limit headroom, CAA, reconciliation) and `deploy/prometheus/alerts.yml`
  (docs/OPERATIONS.md).
- Milestone 7a: write-ahead journal on JetStream (`internal/journal`, R3,
  majority-acked; Hub decisions, OKX events and every report journaled
  before acting/sending); lease elector (`ha.Lease`, JetStream KV, fencing at
  TTL/2); shared FIX store on JetStream (`internal/fixstore`; Trade/DropCopy
  full, Quote checkpointed + PersistMessages=N); promotion = replay → FIX
  open with Logons refused → resend undelivered reports → reconcile →
  accept Logons; PossDup resends ignored; Postgres copy fed from the journal
  (`internal/pgstore`, fills unique per tradeId, built-in migration runner on
  goose-format files); failover and split-brain end-to-end tests with an
  embedded 3-node JetStream cluster (`internal/journal/jstest`).
- Milestone 7b: sub-account sharding (`routes` by client 115 and/or symbol;
  per-account keys, links, limits, Cancel All After, free-margin floor);
  account poller (OKX balance + positions every 5 s on the active node);
  pre-trade risk in the router (`internal/orders/risk.go`: kill switches
  global/symbol/client journaled + cancel scope, instrument and client max
  notional, client notional/minute and orders/second, net position per
  symbol per sub-account incl. working orders, free-margin floor, stale
  account data fails closed); hot reload (SIGHUP, POST /api/risk/reload);
  admin /api/risk, /api/kill, /api/positions; risk metrics and alerts;
  okx-fake with two sub-accounts, balances and positions.

- Milestone 8a: load test harness (`cmd/loadtest`, static and lease modes,
  `-jetstream` for an external cluster, `make loadtest-short` in CI);
  group commit in the router (one JetStream message per batch of events,
  effects after the ack; failed batch rejects its orders); duplicate
  orders-channel pushes skipped; O(1) / O(log n) pre-trade risk sums; one
  JetStream write per outbound FIX message; quickfixgo vendored with a
  buffered outbound channel (busy-spin fix, third_party/quickfix);
  OKX clock sync (`okx.Clock`, start + every 5 min, REST signing, WS login,
  expTime; metrics and alerts; okx-fake enforces the 30 s window);
  chaos suite (one MD feed lost, order links die mid-order, clock skew,
  journal disk full, plus the failover tests). Numbers: docs/OPERATIONS.md.

- FXCubic dialect (agreed with the business, before 8b): per-session
  `dialect` (onezero FIX 4.4 / fxcubic FIX 4.3, spec/FXCUBIC43.xml),
  Username (553) + Password logon, reset on Logon; orders all-or-nothing
  (OKX fill-or-kill; market needs tag 44; one complete fill report per
  order); client = 583 account, `risk.groups` by 583 group; 526 echoes 583;
  no F/G/H; reports held while the session is down and sent with 97=Y after
  Logon; promotion resends only reports since the last FXCubic Logon; both
  dialects side by side; hub-sim FXCubic mode; conformance, disconnect,
  failover and risk-identity tests; product renamed Nexus FIX Bridge
  (binary cmd/nexus-fix-bridge; repo, module and `okxbridge_` metrics
  unchanged).

- Milestone 8b: independent review of the order path (11 findings, all
  fixed; docs/REVIEW.md is the pack for a human reviewer): LastPx from
  avgPx deltas when pushes are missed, state snapshots in the journal
  (kills and resting orders outlive retention), Reset rebuilds risk, fill
  reports wait for the journal (backlog retried; DEVIATIONS #34), kill
  switch applies with the journal down, FXCubic hold queue cleared on
  demote and recent reports re-held on logout, fenced node does no
  lookups, client state pruned, incremental reconciliation fills window;
  journal connect retry at start; Dockerfile (distroless, non-root,
  `-check` healthcheck) + deploy/compose (3 JetStream, Postgres, okx-fake,
  two lease bridges, hub-sim); `cmd/soak` + scripts/soak.sh (`make
  soak-short` in CI); pprof on the admin port; docs/DRILLS.md.
- AWS Secrets Manager provider (`secrets.provider: aws`, required in
  production): stdlib SigV4 client checked against botocore, credentials
  from env or the EC2 instance role (IMDSv2, refreshed before expiry),
  prefix + reference naming, OKX keys as JSON, retries on throttling/5xx,
  errors never contain secret text; IAM policy and rotation in
  docs/OPERATIONS.md "Secrets".
- Operations console (`internal/console`, `console.*` config): HTTPS,
  built-in users (bcrypt) + TOTP authenticator, lockout, per-IP login
  limit, sessions in Postgres (idle / max age), CSRF token, strict CSP,
  optional allowed_networks; roles viewer/dealer/risk/admin; audit log
  (Postgres + JSON log line); Monitor, Message Log (`internal/msglog`
  ring of FIX and OKX order messages, masked), Risk & Limits (changes
  stored; overlay in Postgres applied when an admin saves, at start
  and at takeover), kill switches incl. new `account` scope, Exchanges
  (connection test: vault, WS login, trade on, withdraw off, IP-bound,
  net mode, clock, balance; add/edit applied at next start; disable =
  account kill switch), no approval step (admin changes apply when saved, audited),
  Users; `-create-user` CLI; production admin port serves only health,
  metrics, pprof (DEVIATIONS #35–42).
- Console Counterparties page: every FIX session with the details to give
  the counterparty; an admin makes new passwords (at once, no approval
  step; audited), Nexus shows them once; saved to AWS Secrets Manager
  (`PutSecretValue`/`CreateSecret` on `fix/*`) or, with the env provider,
  sealed in Postgres (`console.SecretOverlay`); loaded live
  (`Bridge.ReloadPasswords`, next Logon) and at takeover. Several
  oneZero-format counterparties allowed (unique `target_comp_id`);
  FXCubic connects with its ONEZERO provider (DEVIATIONS #43–44).
- Setup mode and console restart (agreed: OKX keys typed on the AWS
  website, never in Nexus): a start-up failure (key refused, secret
  missing, position mode, AWS unreachable) runs only the console, which
  shows the problem and a plain-words hint (`bridge.Hint`), tests the key
  and offers Retry (also every 5 min); admin Restart on Monitor (refused
  with working orders; exit 0, Docker restarts). Live-test kit on AWS
  Secrets Manager with `secrets.env_fallback` (`secrets.Chain`), guided
  `deploy/livetest/setup.sh` (DEVIATIONS #45–47). No approval step
  (admin changes apply when saved, audited); Symbols tab: every OKX market under
  its OKX name (`okx_markets`; FXCubic maps 1:1), prices for all, trading
  switched on per market with limits (`risk.markets` + `markets` overlay,
  live; DEVIATIONS #48); Settings tab = Risk & Limits + Users; every
  fill recorded with maker/taker and OKX's fee (Postgres `fills`,
  migration 00003; written directly when there is no journal; Monitor >
  Fills today and a Fills tab with totals and CSV; not sent over FIX,
  agreed); Orders tab (every order's final state and reason, `order_log`
  migration 00004, CSV); Counterparties page
  renamed FIX Connections; speed on Monitor (prices: OKX → Nexus and
  Nexus → FIX ms per symbol; orders: FIX → OKX, OKX answer, total ms for
  the latest 200). Update button (host-side updater via systemd and a
  shared folder, `install-updater.sh`, `nexus` command; DEVIATIONS #49).

Still open: hot key rotation without a restart (today: update the
secret, restart the standby, switch over); the 72 h soak on the business's server; run market data against the real
OKX demo (needs network access to OKX); Heartbeat / TestRequest /
ResendRequest / sequence conformance against the oneZero spec; TLS test;
sharding symbols across WS connections for 500 symbols (currently every feed
carries every symbol); proving 5,000 orders/s in lease mode on
production-class hosts (the sandbox has 2 vCPUs).

Next: WORM audit shipping, TLS on FIX, oneZero spec conformance. Also
open: SSO for the console, QR code for authenticator setup (today: setup
key and otpauth link).

Decisions taken (change if you disagree):
- Config is JSON (stdlib, strict unknown-field rejection) instead of YAML; the
  YAML libraries were not reachable from the build environment.
- quickfixgo v0.9.13 (v0.9.6 has a data race in session stop).
- gorilla/websocket will be used for OKX (coder/websocket needs Go 1.26).
- HA in milestone 6 is operator-driven (static role + admin promote/demote);
  it cannot prevent split brain. The JetStream lease elector (milestone 7)
  implements the same `ha.Elector` interface.
- Metric names use the `okxbridge_` prefix; the registry is per process.
- `google.golang.org/protobuf` (Prometheus dependency) is pinned to its
  GitHub mirror like the `golang.org/x` modules; so are
  `go.uber.org/automaxprocs`, `gopkg.in/yaml.v3` and `gopkg.in/check.v1`
  (pulled in by nats-server and pgx).
- Milestone 7 is split in two PRs (7a journal + failover, 7b sharding +
  risk), agreed with the business.
- The journal (JetStream, majority ack) is the synchronous write before any
  FIX send; Postgres is fed from it (agreed; DEVIATIONS #26).
- Migrations use goose's file format with a small built-in runner (goose's
  dependencies were not reachable from the build environment).
- Journal replay reads the whole retention window (72 h) on every
  promotion, starting from the newest state snapshot (written every
  `snapshot_every`, default 1 h, so kills and resting orders outlive it).
- Tests that need Postgres read `OKXBRIDGE_TEST_PG_DSN` and skip without it;
  CI runs a Postgres service.
- quickfixgo is vendored in `third_party/quickfix` (v0.9.13 + a buffered
  outbound channel; `replace` in go.mod). Upgrade per its PATCHES.md.
- Milestone 8 is split in two PRs (8a performance + clock + chaos, 8b
  review + packaging + soak + drills), agreed with the business.
- Product name Nexus FIX Bridge; the repo, Go module path and metric
  prefix keep their names (agreed: rename the product only).
- FXCubic choices (agreed): fill-or-kill for every FXCubic order; market
  orders without 44 rejected; client = 583 account, limits by 583 group.
  Open with FXCubic: docs/FXCUBIC.md "Open questions" (DEVIATIONS F1–F12).
- Secrets in production come from AWS Secrets Manager (agreed with the
  business; Nexus runs on EC2). The client is written on the standard
  library (SigV4 + IMDSv2) because the AWS SDK was not reachable from the
  build environment; HashiCorp Vault / Google are not implemented.
- Counterparties (agreed): Nexus, as the LP, makes the session passwords
  (applied at once without an approval step, shown once; AWS Secrets Manager, sealed in Postgres with
  the env provider); admin only.
  FXCubic connects with its ONEZERO provider (oneZero format, own
  sessions); FXCubic maps its instruments 1:1 to OKX market names (okx_markets).
- Console choices (agreed with the business): built-in users + TOTP (no
  SSO yet), no approval step (an admin's change applies when saved,
  audited; agreed, one user while the system is brought up), console reachable from the internet over HTTPS; first
  release covers login/roles/audit, Monitor + Message Log, Risk + kill
  switches, Exchanges. Console state lives in Postgres (migration 00002);
  pages are plain HTML/JS embedded in the binary (no build step, no
  outside code).
- Journal records are grouped: one JetStream message (kind `batch`) per
  router batch; `journal.Decode` / `Replay` expand it.

## Build brief

# Build: okx-fix-bridge — OKX as a FIX liquidity provider for oneZero Hub (Go)

## Context
We run a oneZero Hub that connects to LPs as a FIX 4.4 INITIATOR using the provider type
"ONEZERO" (provider_dualfix): one Quote session and one Trade session, each with its own
SenderCompID/TargetCompID, port, password (tag 554), SSL, a 10 s logon timeout, a host list
for failover, and OnBehalfOfCompID (115) override enabled. Reference config:
docs/reference/onezero_provider_template.json (hosts and passwords removed). Authoritative wire spec: docs/oneZero_LP_FIX_spec.pdf — when this prompt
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
