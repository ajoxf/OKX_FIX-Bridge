# Deviations from the oneZero LP FIX spec

Every place the bridge behaves differently from the oneZero spec, or from
standard FIX 4.4, is listed here with a reason. To be reviewed with oneZero
during conformance.

| # | Area | Behaviour | Reason | Status |
| --- | --- | --- | --- | --- |
| 1 | TimeInForce Day (59=0) | Sent to OKX as a GTC limit | OKX has no Day time-in-force | Confirm with oneZero |
| 2 | Off-tick prices / off-lot sizes | Rejected with reason, never rounded | The executed order must equal the Hub's order | Confirm |
| 3 | OKX hedge (long/short) mode | Not supported; sub-accounts must be in net mode | Hub orders carry no open/close intent | Confirm |
| 4 | Margin spot market BUY | Rejected; use limit IOC | OKX reads `sz` as quote currency for these | Confirm |
| 5 | Stale price | Sent as W with NoMDEntries=0 (empty book), once, until fresh data returns | Hub must stop routing on a stale OKX price; confirm the expected signal (empty W, Y, or SecurityStatus) | Confirm |
| 6 | Snapshot-only request (263=0) | Returns the bridge's cached book; empty if the symbol was not already streaming | No synchronous OKX book fetch on the quote path | Confirm |
| 7 | Incremental refresh (X) | Not supported; full refresh (W) only, max 10/s per symbol | Simpler, and matches books5 snapshots | Confirm |
| 8 | Feed arbitration | Newest OKX book wins by exchange timestamp, seqId breaks ties within a millisecond | seqId equality across two OKX connections is not documented; to verify on OKX demo | Verify on demo |
| 9 | Orders without a fresh OKX price | Rejected ("no fresh OKX price"); the Hub must be subscribed to the symbol's market data | Fail closed: no price collar is possible without a fresh mid | Confirm |
| 10 | Fill learned only from a REST lookup (lost WS push) | Reported with LastPx = OKX fillPx, else avgPx | OKX lookup returns the last fill price, not each fill's | Confirm |
| 11 | Reports while the Hub session is down | Stored with their sequence numbers (file store, no reset on logon); the Hub recovers them with a ResendRequest on its next Logon. Fills missed on the OKX side are found by reconciliation and sent with PossResend (97=Y) | Standard FIX recovery; the Hub must not reset sequence numbers on logon | Confirm |
| 12 | Order state durability | In memory until the journal (milestone 7) | Staged delivery | Open |
| 13 | Replace (35=G) | Done with OKX native amend-order (same OKX order, queue rules per OKX). Only resting limit / post-only orders; symbol, side, order type and TIF cannot change; new qty must exceed the filled qty. Replaced (150=5) is sent when OKX confirms (orders push `amendResult`=0), else 35=9 | OKX has no cancel/replace; amend keeps the order's fills | Confirm |
| 14 | Cancel (35=F) | Canceled (150=4) is sent only when OKX's orders push confirms it, with ClOrdID = the cancel's ClOrdID and 41 = the order's ClOrdID. No PendingCancel (150=6) report | OKX's cancel ack only means the request was accepted | Confirm whether oneZero wants 150=6 |
| 15 | OrderCancelReject reasons (102) | 0 too late (filled/cancelled, OKX 51400–51402, 51503), 1 unknown order, 3 already pending, 6 duplicate ClOrdID, 99 other (text in 58) | FIX 4.4 codes | Confirm |
| 16 | OrderStatusRequest (35=H) | Answered from the bridge's order state (kept current by OKX pushes, lookups and reconciliation), not a REST call per request; unknown order → 150=I, 39=8, 58 "unknown order" | Keeps REST off the order path | Confirm |
| 17 | Drop copy content | Every 35=8 sent to the Trade session is mirrored unchanged (including 128 DeliverToCompID). OKX fills the bridge did not cause are sent as 35=8 150=F with custom tags 20001=Y and 20002=OKX account, ClOrdID `OKX-<tradeId>` | Custom tags are placeholders (spec/ONEZERO44.xml) until the oneZero spec is checked | Confirm tags |
| 18 | Cancel All After | Armed with `cancel_all_after_s` (default 15 s) within a second of the Trade session logging on, renewed every 5 s while it stays up, not renewed when it drops (OKX then cancels the account's open orders), disarmed (0) on clean shutdown | Protects against a dead Hub or bridge | Confirm timeout with dealing |
| 19 | Shutdown | New orders rejected ("bridge shutting down"), working orders cancelled at OKX and the cancels reported, then FIX Logout | Never leave orders working without a session | Confirm |
| 20 | OKX rate limits | Requests over the limit are rejected at once (39=8 / 35=9, 58 "rate limit: …"), never queued; buckets cap any 2 s window at the limit | Back-pressure rule: no growing queues, no surprise delays | Confirm |
| 21 | Standby node | Does not listen on the FIX ports (Hub fails over via its host list); `/readyz` 503 | Brief: standby does not listen | Confirm the Hub's host-list failover timing |
| 22 | Failover (lease mode) | Order state is rebuilt from the journal; Trade and DropCopy sequence numbers and messages continue from the shared JetStream store (no reset). The Quote session's sender sequence number jumps forward on takeover and the gap is filled (market data is never resent). Logons are refused ("LP not ready, retry") while a node is taking over | Market data resend is meaningless; refusing Logons until reconciled meets "replay, restore seqnums, reconcile, THEN accept orders" | Confirm the Hub tolerates the Quote gap fill |
| 24 | Market data after failover | Subscriptions are per connection and not journaled: the Hub must re-send MarketDataRequests after Logon on the new node | Standard Hub behaviour after a reconnect | Confirm |
| 25 | PossDup resends | A D / F / G with PossDupFlag=Y whose ClOrdID is already known is ignored (no reject); unknown ones are processed | FIX resend semantics after a sequence gap | Confirm |
| 26 | "Write to Postgres, then send FIX" | The synchronous write before any FIX send is the JetStream journal (majority-acknowledged, R3). Postgres is a copy fed from the journal moments later | Agreed with the business (one synchronous write on the order path) | Agreed |
| 23 | Instrument not live at OKX | Orders rejected ("not live") while OKX reports suspend / preopen etc. | Never send to an instrument OKX will refuse | Confirm |
| 27 | Spot "net position" | The sub-account's balance of the base currency (includes inventory held before the bridge traded), checked worst case with working orders | OKX spot has no position; the balance is what the account holds | Confirm with risk |
| 28 | Position between OKX reads | Last balance/positions read (every 5 s) plus fills received since; a fill both in the read and received after it is counted twice (overstates, never understates) | Conservative until a fills-sequenced position feed exists | Confirm |
| 29 | Missing or stale account data | Orders on the sub-account are rejected once its last read is over 60 s old | Fail closed | Confirm |
| 30 | Free margin | OKX `adjEq − imr` (USD); `totalEq` for simple/cash accounts | OKX fields; floor per sub-account | Confirm with risk |
| 31 | Client identity for risk and routing | OnBehalfOfCompID (115) only; tag 1 Account is not used | Agreed with the business | Agreed |
| 32 | Kill switch | Rejects new orders and amends in scope and cancels working orders in scope; cancels are always allowed | Agreed with the business | Agreed |
| 33 | Risk reload | Per node (each node reads its own config file plus the shared console overlay, #39); kill switches are journaled and shared | Config files are deployed identically to all nodes | Confirm |
| 34 | Reports when the journal write fails | A report carrying a fill waits for its journal record (held and retried); a report without a fill (reject, cancel, new) is sent at once, without a journal record | Holding a reject would leave the counterparty waiting on an order that never reached OKX; a fill is safe at OKX meanwhile | Confirm (8b review) |
| 35 | Approval of risky changes (brief: a second admin) | No approval step: an admin's change to limits or exchange accounts applies when saved, audited as `change.apply` with its reason; only admins change limits (was: any admin approved, including the requester) | Business decision: one user while the system is brought up | Agreed |
| 36 | Console access (brief: admin network only) | Console reachable from the internet over HTTPS; authenticator code required for every user, lockout after 5 failures, per-address login limit, optional `allowed_networks` | Business decision (console release) | Agreed |
| 37 | Console login (brief: SSO) | Built-in users, bcrypt passwords and an authenticator app (TOTP); no SSO yet | Business decision (console release) | Agreed |
| 38 | Audit trail (brief: WORM storage) | Console and admin actions in Postgres (`console_audit`, append-only by the application) and a JSON `AUDIT` log line; not yet shipped to WORM storage | WORM shipping is a later item | Open |
| 39 | Limits edited in the console | Stored in Postgres as an overlay on the config file, shared by all nodes, applied when an admin saves them and at every takeover; covers client, group and instrument limits and free-margin floors (routes and rate limits stay in the file) | One source for all nodes; the router applies these live | Internal |
| 40 | Exchange accounts edited in the console | Saved in Postgres when an admin saves them and applied when a node starts; a new account starts disabled; enabling needs a passing connection test; **Disable** is an account kill switch and acts at once | Order links and keys are set up at start | Internal |
| 41 | Admin port in production | Only `/healthz`, `/readyz`, `/metrics` and `/debug/pprof`; every action goes through the console (login, role, audit) | No unauthenticated actions in production | Internal |
| 42 | Message Log | The last `console.message_log_size` FIX and OKX order messages per node, in memory; market data and heartbeats are not kept; passwords and OKX keys masked | Live view for dealers; FIX logs and the journal remain the records | Internal |

| 43 | FIX passwords changed in the console (brief: from env / secret store only) | An admin makes a new password for chosen sessions (applied at once, no approval step: agreed with the business; audited as `fix.password.new`): Nexus makes it (24 characters), saves it in the vault and shows it once to that admin, to read to the counterparty by phone. AWS Secrets Manager: `PutSecretValue` / `CreateSecret`, role limited to `fix/*`; env provider (dev, UAT, live test): sealed with the console key in Postgres, taking precedence over the environment. Used from the next Logon; never listed, logged or audited. OKX keys are still never entered in the console | The LP sets the passwords; a dealer connects a counterparty without editing files | Agreed with the business |
| 44 | Several counterparties in the oneZero format | Any number of oneZero-format session pairs (each its own CompIDs and ports; `target_comp_id` must be unique); FXCubic connects with its ONEZERO provider on its own pair. ClOrdIDs are unique per session | FXCubic's LP setup takes the oneZero format | Agreed with the business |

| 45 | Setup mode instead of failing to start | When an OKX account cannot be set up at start (key refused, secret missing, position mode, AWS unreachable), Nexus runs only the console, which says why and what to do, tests the key in the vault and offers Retry; nothing trades and no FIX port opens. Fail-closed is kept: no partial trading | A team without Linux experience fixes start-up problems from the console | Agreed with the business |
| 46 | Restart from the console | Admin-only Restart (and Retry in setup mode), refused while orders are working, audited; the process exits cleanly and Docker's restart policy starts it again | No server commands for routine restarts | Agreed with the business |
| 47 | Live-test kit reads secrets from AWS with a local fallback | `secrets.env_fallback` (aws only, refused in production): OKX keys only from AWS (typed on the AWS website), database address and console key only from `live.env`, FIX passwords from AWS or else `live.env` | Keys never in a file on the server; the console still opens when AWS is unreachable, and says so | Agreed with the business |
| 48 | Symbols (brief: symbol map from config, Hub symbol → instId) | `okx_markets`: every OKX market of the listed types (spot, swaps, futures) is offered over FIX under its OKX name (FXCubic maps 1:1); prices for all, on request; trading only for markets switched on with limits on the Symbols tab (`risk.markets`, overlay `markets` in Postgres, applied live like risk limits). Inverse contracts are left out. On a live-test node a market switched on may trade without being in `live_test.symbols` (the per-order value cap still applies). Configured `instruments` keep working under their own names | FXCubic maps OKX names 1:1; no file editing | Agreed with the business |
| 49 | Software updates from the console (brief: drain + fail over to an upgraded standby) | On the single-server kit an admin clicks **Update** on Monitor: a host-side updater (systemd, `deploy/livetest/nexus-updater.sh`, installed once) pulls `main` fast-forward only and rebuilds while Nexus runs, then restarts it (about 30 s of downtime; refused while orders work; audited `node.update`). The console only writes a request file; the updater runs a fixed set of commands. Lease mode keeps the standby-first procedure | One server, a non-technical team | Agreed with the business |

## FXCubic dialect (FXCubic FIX API v1.2.2)

Behaviour on sessions with `dialect: "fxcubic"`, where it differs from the
FXCubic document or needs FXCubic's confirmation. Details:
[`FXCUBIC.md`](FXCUBIC.md).

| # | Area | Behaviour | Reason | Status |
| --- | --- | --- | --- | --- |
| F1 | Order execution | Every order goes to OKX as fill-or-kill (filled in full or rejected) | FXCubic has no partial-fill or cancelled status | Agreed with the business |
| F2 | Several OKX trades for one order | One fill report: LastQty = OrderQty, LastPx = OKX average price | Same as F1 | Confirm with FXCubic |
| F3 | Market order without 44 | Rejected ("needs its worst acceptable price") | Nexus never picks a price for a client | Agreed with the business; confirm FXCubic always sends 44 |
| F4 | Fill ExecType | 150=2 by default, `fill_exec_type` "F" possible | FXCubic's table says 2, its LastQty text says F | Confirm with FXCubic |
| F5 | 526 SecondaryClOrdID | Echo of 583 | FXCubic v1.2 moved the account-ticket-group id to 583 | Confirm with FXCubic |
| F6 | Client identity | Account part of 583 (else tag 1); group part selects `risk.groups` limits | FXCubic sends no 115 | Agreed with the business |
| F7 | Malformed 583 | Order rejected with reason; missing 583 allowed unless `require_link_id` | FXCubic requires numeric account and ticket | Confirm with FXCubic |
| F8 | Reports while the session is down | Held and sent after the next Logon with 97=Y | Sequence numbers reset at every Logon; no ResendRequest possible | Confirm FXCubic accepts them |
| F9 | Stale prices | W with no entries (268=0) | FXCubic's Y reasons cover only unknown symbol and duplicate MDReqID | Confirm with FXCubic |
| F10 | Conformance symbols | XAUUSD and BTCUSD instead of EURUSD and GBPUSD | OKX lists no FX pairs | Confirm with FXCubic |
| F11 | Cancel, amend, status (F, G, H) | Not routed (BusinessMessageReject) | Not in the FXCubic API; FXCubic orders never rest | — |
| F12 | Outbound Trade messages | Stored until the next Logon reset | Lets a promoted node know which reports were sent | Internal |
