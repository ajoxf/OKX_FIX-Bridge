# Conformance checklists

FXCubic: the conformance test is automated and mapped in
[`FXCUBIC.md`](FXCUBIC.md#conformance-test). The rest of this file is the
oneZero UAT checklist.

## oneZero UAT

Run against the UAT bridge on OKX demo trading, with hub-sim first and then the
real oneZero UAT Hub.

## Session layer (milestone 1–2)

- [x] Quote and Trade sessions log on with correct CompIDs and password (automated test)
- [x] Wrong password is rejected; session never logs on (automated test)
- [x] Passwords never appear in logs (554 masked)
- [ ] TLS with a valid certificate, Hub validating certificates
- [ ] Heartbeat / TestRequest / ResendRequest / SequenceReset per oneZero spec
- [ ] Reconnect keeps sequence numbers (no reset on logon)
- [x] Standby does not listen; promotion opens the ports and trading works; demotion closes them and fences orders (end-to-end)
- [ ] Failover to DR host from the Hub's host list (needs the real Hub)

## Market data (milestone 3)

- [x] Subscribe / unsubscribe per symbol; unknown symbol rejected (35=Y) (end-to-end test vs okx-fake)
- [x] Multi-symbol request under one MDReqID
- [x] Stale feed pulls the price within `stale_after`, restored on fresh data (end-to-end test)
- [x] Both OKX connections drop: feeds reconnect, resubscribe, quotes resume (end-to-end test)
- [x] SWAP sizes converted from contracts to base units (end-to-end test)
- [ ] Same checks against real OKX demo (BTC-USDT spot) — needs a host that can reach OKX
- [ ] Confirm with oneZero how a pulled price must be signalled (DEVIATIONS #5)

## Orders (milestones 4–5)

- [x] IOC full fill, partial fill, no fill (Canceled with reason) (end-to-end vs okx-fake)
- [x] FOK kill (end-to-end)
- [x] GTC limit rests, is amended (150=5) and cancelled (150=4) (end-to-end)
- [x] Cancel race with fill: 35=9 too late, then the fill (unit + end-to-end)
- [x] Cancel / replace rejects: unknown, too late, pending, duplicate ClOrdID, amend failed at OKX (unit + end-to-end)
- [x] Cancel falls back to REST when no order link is ready (unit)
- [x] Order status request (150=I) (end-to-end)
- [x] Push lost while the WS is down: reconciled on reconnect, reported once with PossResend=Y (end-to-end)
- [x] Unexplained OKX fill → drop copy with 20001=Y, once (end-to-end)
- [x] Cancel All After armed while the Trade session is up, not renewed when it drops, disarmed on shutdown (end-to-end)
- [x] Shutdown rejects new orders and cancels working orders, reporting the cancels (end-to-end)
- [x] Market order (end-to-end)
- [x] SWAP: Hub base units ↔ OKX contracts (end-to-end)
- [x] Rejects: size, price collar, no fresh price, duplicate ClOrdID, OKX sCode (end-to-end)
- [x] Lost ack with pushed fills; lost order → Rejected after the lookup window; lookup errors never guessed (unit + end-to-end)
- [x] Duplicate / out-of-order pushes from several links: LastQty always sums to CumQty (unit)
- [ ] Same suite on OKX demo, then a LIVE test account (`cmd/live-check`, docs/LIVE_TESTING.md)
- [ ] Rejects: expired (expTime) on real OKX
- [x] Drop copy mirrors every execution report (end-to-end)
- [ ] Hub resends after reconnect: reports sent while the Trade session was down arrive via ResendRequest (needs the real Hub's sequence-number behaviour)
- [ ] Confirm drop copy custom tags and cancel behaviour with oneZero (DEVIATIONS #13–#17)

## Resilience and operations (milestone 6)

- [x] Per-instrument and per-account OKX rate limits; kill-switch cancels queue past the limit (unit)
- [x] Standby never touches OKX's trade API (Cancel All After untouched, nothing sent on shutdown) (end-to-end)
- [x] `/metrics` exports every metric the alert rules use (end-to-end)
- [ ] Load Prometheus with `deploy/prometheus/alerts.yml` and verify the rules (promtool check rules)
- [ ] Latency target p99 < 1 ms FIX-in to OKX-out measured under load (milestone 8)

## Journal and failover (milestone 7a)

- [x] Journal on an R3 JetStream stream; appends survive one node down and are refused without a majority (test)
- [x] Leader lease: one active node; step-down; leader fences itself before the lease can expire; takeover < 5 s (tests)
- [x] Kill the active node with an order resting; it fills while no node listens; the standby takes over in < 5 s, reports the fill once, keeps FIX sequence numbers, trades, and still rejects the old ClOrdIDs (end-to-end)
- [x] Partition the active node from the journal: it fences itself first, then the standby takes over (end-to-end)
- [x] Crash between journaling an OKX fill and reporting it: the report is regenerated on replay (unit)
- [x] Postgres copy: each fill once (unique OKX tradeId), each report once, across a failover (end-to-end, CI Postgres)
- [ ] Hub host-list failover timing and Quote-session gap fill with the real oneZero Hub (DEVIATIONS #22, #24)
- [ ] Journal throughput under load (target 5,000 orders/s across shards; milestone 8)

## Sharding and pre-trade risk (milestone 7b)

- [x] Routes send a client's orders to another sub-account; each sub-account has its own Cancel All After; positions per account and in total (unit + end-to-end)
- [x] Kill switch per client / symbol / global: blocks new orders and amends, cancels working orders, reported with the reason; off again; survives failover (unit + end-to-end)
- [x] Client limits (tag 115): max notional per order, notional per rolling minute, orders per second, per-client overrides (unit)
- [x] Net position per symbol per sub-account, worst case with working orders, moved by fills between account reads (unit)
- [x] Free-margin floor; stale account data fails closed (unit + end-to-end)
- [x] Hot reload of risk settings; structural changes refused (end-to-end)
- [ ] Limits and floors agreed with dealing / risk for UAT
