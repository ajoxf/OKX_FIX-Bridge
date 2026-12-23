# Order path review pack (milestone 8b)

For the engineer doing the independent human review. It lists what was
reviewed, what an independent AI review found and how each finding was
fixed, and where to look hardest.

## What to read, in order

1. `CLAUDE.md` (rules), `docs/DESIGN.md`, `docs/FXCUBIC.md`.
2. `internal/orders/router.go`: the single-goroutine router: `Run`,
   `handle`, `onNew`, `apply`, `report`, `checkTimers`, `onLookup`.
3. `internal/orders/journal.go`: group commit (`journal`, `after`,
   `drainRound`), deferred records (`journalLater`, `retryBacklog`),
   snapshots, `Replay` / `replayOne`, outbox.
4. `internal/orders/risk.go`: pre-trade checks, kill switches, positions.
5. `internal/bridge/bridge.go`: `promote` (replay → FIX open, Logons
   refused → resend undelivered → unfence → reconcile → accept), `demote`,
   `reconcile`.
6. `internal/fixserver/trades.go`, `fxcubic.go`: FIX in/out, FXCubic hold
   queue.
7. `internal/okx/privatews.go`: order links and link pool.

Run: `make check` (with `OKXBRIDGE_TEST_PG_DSN` for the Postgres tests),
`make loadtest-short`, `scripts/soak.sh 10m`.

## Findings of the independent review and their fixes

| # | Severity | Finding | Fix | Test |
| --- | --- | --- | --- | --- |
| 1 | High | A report covering several OKX trades (a push was missed, or a lookup/reconciliation) used the last trade's price as LastPx; FXCubic's single fill had 31 ≠ 6 | LastPx of such a report is the average price of the added quantity, from OKX's average prices | `TestReviewLastPxWhenPushesMissed` |
| 2 | High | Kill switches and resting orders older than the journal retention (72 h) were lost on any restart or failover | The active node journals a snapshot of live orders and kill switches every `orders.snapshot_every` (1 h) and after each takeover; replay starts from it | `TestReviewSnapshotOutlivesRetention` |
| 3 | Medium | `Reset` kept risk state: a node demoted and promoted again double-counted working exposure | `Reset` rebuilds working totals, fills since the last account read and the reads; replayed fills keep their journal time | `TestReviewResetRebuildsRisk` |
| 4 | Medium | A fill report was sent even when its journal write failed (write-ahead breach) | Fill reports wait for their record (held, retried every second); reports without a fill are still sent (DEVIATIONS #34, to confirm) | `TestReviewFillReportWaitsForJournal` |
| 5 | Medium | A kill switch did nothing while the journal was down | Applied at once on the node (fail closed), journaled when the journal is back; the operator is told | `TestReviewKillSwitchWithJournalDown` |
| 6 | Medium | FXCubic hold queue survived demotion: duplicates after a re-promotion | Cleared on demotion (lease mode: the journal decides what is resent) | `TestFXCubicHoldQueueResendWindow` |
| 7 | Medium (plausible) | FXCubic reports queued but never written before a drop were lost (store reset at next Logon) | Reports sent within `fix.fxcubic.resend_window` before a drop are sent again after Logon with 97=Y (FXCubic dedupes by ExecID) | `TestFXCubicHoldQueueResendWindow` |
| 8 | Low | A timed-out router call could still write the caller's variables later (race); `Reset` failures ignored | Router calls wait for their result once queued (give up only if the router stopped); `Replay` returns through a channel; promotion aborts if `Reset` fails | full suite with `-race` |
| 9 | Low | A fenced node kept looking orders up and journaling | Timers skip lookups while fenced | — |
| 10 | Low | A batch stored despite a lost ack: replay rebuilt the dropped order and rejected it twice | The drop is journaled when the journal is back | covered by 4's backlog |
| 11 | Low | Per-client rate and notional state never pruned (FXCubic: many retail accounts) | Pruned each minute when idle | `TestReviewClientStatePruned` |

Found while preparing the soak (same PR):

- Reconciliation read 72 h of OKX fills on every pass and pruned order ids
  after 24 h, so fills of older own orders could be reported as
  unexplained. Now the first pass after a start or takeover reads
  `orders.reconcile_fills_lookback` (72 h), later passes read from 15 min
  before the previous pass, ids of pruned orders are kept for the
  lookback, and working-order lookups have their own time budget.
- Timers scanned every order of the day every 50 ms; they scan only live
  orders now.
- The node retries its first journal connection for up to 2 minutes
  (a JetStream cluster that is still forming), instead of exiting.

## Where a human reviewer should look hardest

1. **Lease timing vs. in-flight sends**: TTL 3 s, fencing at TTL/2, WS
   write deadline 2 s. Write-ahead should make a late send safe (the order
   is journaled before it is sent, so the new node knows it), but the
   margins are thin. A chaos test with a slow WS writer is worth adding.
2. **quickfixgo buffered outbound channel (vendored patch) with
   ResetOnLogon**: ordering of held FXCubic reports sent in `OnLogon`
   relative to the Logon reply.
3. **Reconciliation at scale**: one REST lookup per working order (20 s
   budget); with many resting orders, consider OKX's batch order query.
4. **`toHub` division by `lot_multiplier`**: a multiplier whose inverse
   does not terminate (e.g. 3) gives long decimals in CumQty/LeavesQty.
   Config should only allow multipliers that are powers of ten, or
   reports should carry the exact base quantity.
5. **Determinism of replayed ExecIDs** (`N-`, `T-`, `C-`, `R-`, `A-`
   prefixes): outbox de-duplication and the FIX store comparison depend
   on it; `T-<id>-acc<qty>` ids and the `order.unpend` replay (it does not
   remove the cancel's ClOrdID alias) deserve regression tests.
6. **Per-instrument rate limit**: the bucket allows at most 60 requests in
   any 2 s window but only about 15 per second sustained (burst 30,
   refill 30 per 2 s). Confirm this is the intended trade-off.
