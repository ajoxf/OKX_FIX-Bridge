# Failover and DR drill runbook

Run every drill in UAT first (OKX demo, okx-fake or `deploy/compose`), then
in production in a quiet window agreed with dealing. Each drill has a goal,
steps, what to check, and how to back out. Record the date, who ran it,
timings and anything unexpected in the drill log at the end.

Production layout assumed (docs/OPERATIONS.md): two bridge nodes in the
primary site (A active, B hot standby) and one in the DR site (C standby),
a 3-node JetStream cluster spread over the sites, Postgres with a
synchronous replica, the Hub's and FXCubic's host lists containing every
bridge node.

Actions below are console buttons (log in as admin at `https://<node>:8443`):
**Switch over…** on the Monitor tab, **Kill switch…** on Monitor or Risk &
Limits, the node's role in the header. The API paths given are the console
API behind the same login (and, in dev / UAT only, the admin port).

## Before any drill

- [ ] Dealing informed; no large orders planned in the window.
- [ ] Monitor tab green: one ACTIVE node, journal 3/3 in sync, FIX
      sessions logged on, Cancel All After armed, 0 reconciliation breaks.
- [ ] Header of every node's console: exactly one ACTIVE (`GET /api/ha`).
- [ ] Working orders noted (Monitor tab of the active node).
- [ ] Alerts muted only for the expected ones (node down, session down),
      never for split brain or reconciliation breaks.

After every drill:

- [ ] One active node, journal 3/3, sessions logged on.
- [ ] Reconciliation run on the active node shows 0 breaks
      (`okxbridge_reconciliation_unknown_open_orders` = 0).
- [ ] Every order sent during the drill has a final report on the Hub /
      FXCubic side and in the Message Log; no fill reported twice
      (same ExecID twice without 97=Y).
- [ ] Kill switches as before (Risk & Limits tab).

## Drill 1: planned switchover (upgrade or maintenance)

Goal: move trading from A to B with no lost orders; the counterparties
reconnect through their host lists.

1. Confirm B is healthy: `/healthz` 200, `/api/ha` standby, order links
   ready on the Connectivity tab.
2. On A: **Switch over…** (`POST /api/ha/demote`; lease mode: A releases the lease).
3. Watch B: "node is ACTIVE" in its log; `okxbridge_active` 1 on B within
   5 s.
4. Watch the Hub / FXCubic reconnect to B (sessions logged on in Monitor).
5. Send one small test order per counterparty; check fill and report.

Pass: B active < 5 s after demote; sessions back < 30 s; no rejects other
than "standby" during the switch.
Back out: **Switch over…** on B (A takes the lease back).

## Drill 2: unplanned failover (active node dies)

Goal: kill the active node without warning; B takes over by itself.

1. Optionally place a small resting order (oneZero GTC) so a fill during
   the takeover can be checked.
2. Kill A hard: power off the VM, or `docker kill`, or `kill -9`.
3. B: lease acquired after at most one lease TTL (3 s); log shows journal
   replayed, reports resent, reconciliation, "node is ACTIVE".
4. Counterparties reconnect to B. Reports decided before the crash that
   never reached them arrive with PossResend (97=Y).
5. Check the resting order is known on B (Monitor tab, Working orders) and that a
   fill during the takeover is reported once.
6. Restart A: it comes back as standby (never two actives).

Pass: B active < 5 s; no order without a final report; no duplicate fill
without 97=Y; A rejoins as standby.

## Drill 3: journal node loss and quorum loss

Goal: lose one JetStream node (nothing changes), then two (trading stops
safely).

1. Stop one JetStream node. Expect: no effect on trading; journal 2/3.
2. Restart it; journal back to 3/3.
3. Stop two JetStream nodes. Expect within seconds: the active node
   fences itself ("lease lost"), new orders rejected "journal unavailable",
   FIX Logons refused. OKX's Cancel All After cancels working orders
   within 15 s if the bridge cannot.
4. Restart both; one node takes the lease and resumes after replay and
   reconciliation.

Pass: never two active nodes; no order sent to OKX without a journal
record; trading resumes by itself after quorum returns.

## Drill 4: DR site promotion (primary site lost)

Goal: run from the DR site when the primary site is gone.

1. Isolate the primary site (firewall both bridge nodes and the primary
   JetStream node(s) off the network).
2. If the JetStream nodes left in DR still form a majority, C takes the
   lease by itself. If not (e.g. two of three JetStream nodes were in the
   primary site), restore quorum by the JetStream disaster procedure
   first; the bridge waits for the journal and does not trade without it.
3. Confirm the Hub and FXCubic host lists reach C; they reconnect.
4. Check C's OKX API keys are bound to C's public IP (OKX rejects keys
   from unlisted IPs).
5. Trade a small test order per counterparty.
6. Fail back: bring the primary site back as standby, then run Drill 1
   from C to A.

Pass: C trading within the agreed RTO; no lost or duplicate fills.

## Drill 5: OKX outage

Goal: OKX unreachable (network or OKX incident).

1. Block outbound traffic to OKX from the active node.
2. Expect: prices pulled within 2 s (stale), new orders rejected "no fresh
   OKX price", order links down, Cancel All After not renewed (OKX cancels
   working orders after 15 s on its side).
3. Unblock: feeds and links reconnect; reconciliation reports anything
   that happened meanwhile, with 97=Y.

Pass: no stale price sent; no order sent while unsure; every working order
accounted for after recovery.

## Drill 6: counterparty disconnects

1. Drop the Hub's and FXCubic's connections (firewall for 30 s).
2. For FXCubic: reports decided meanwhile, and those sent in the last
   `fix.fxcubic.resend_window`, arrive after the next Logon with 97=Y.
3. Cancel All After disarms when the Trade sessions are down (working
   orders cancelled by OKX after 15 s) and re-arms on Logon.

## Drill 7: kill switch

1. **Kill switch…** global on (risk or admin role); check new orders rejected and working orders
   cancelled.
2. Fail over (Drill 1); check the kill switch is still on at the new active
   node.
3. Turn it off; check orders flow.

## Drill log

| Date | Drill | Ran by | Result | Takeover time | Notes |
| --- | --- | --- | --- | --- | --- |
| | | | | | |
