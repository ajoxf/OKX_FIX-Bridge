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
